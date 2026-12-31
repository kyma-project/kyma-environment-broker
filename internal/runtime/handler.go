package runtime

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/errors"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/kyma-project/kyma-environment-broker/internal/process/steps"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kyma-project/kyma-environment-broker/internal/broker"

	"slices"

	"github.com/kyma-project/kyma-environment-broker/internal/ptr"

	"github.com/kyma-project/kyma-environment-broker/common/pagination"
	pkg "github.com/kyma-project/kyma-environment-broker/common/runtime"
	"github.com/kyma-project/kyma-environment-broker/internal"
	"github.com/kyma-project/kyma-environment-broker/internal/httputil"
	"github.com/kyma-project/kyma-environment-broker/internal/storage"
	"github.com/kyma-project/kyma-environment-broker/internal/storage/dberr"
	"github.com/kyma-project/kyma-environment-broker/internal/storage/dbmodel"
)

const defaultOperationCount = 20

func checkIfLabelIsTrue(val string) bool {
	return val == "true"
}

type Handler struct {
	instancesDb         storage.Instances
	operationsDb        storage.Operations
	bindingsDb          storage.Bindings
	instancesArchivedDb storage.InstancesArchived
	actionsDb           storage.Actions
	converter           Converter
	defaultMaxPage      int
	k8sClient           client.Client
	logger              *slog.Logger
}

func NewHandler(storage storage.BrokerStorage, defaultMaxPage int, defaultRequestRegion string,
	k8sClient client.Client, logger *slog.Logger) *Handler {
	return &Handler{
		instancesDb:         storage.Instances(),
		operationsDb:        storage.Operations(),
		bindingsDb:          storage.Bindings(),
		instancesArchivedDb: storage.InstancesArchived(),
		actionsDb:           storage.Actions(),
		converter:           NewConverter(defaultRequestRegion),
		defaultMaxPage:      defaultMaxPage,
		k8sClient:           k8sClient,
		logger:              logger.With("service", "RuntimeHandler"),
	}
}

func (h *Handler) AttachRoutes(router *httputil.Router) {
	router.HandleFunc("/runtimes", h.GetRuntimes)
}

func unionInstances(sets ...[]pkg.RuntimeDTO) (union []pkg.RuntimeDTO) {
	m := make(map[string]pkg.RuntimeDTO)
	for _, s := range sets {
		for _, i := range s {
			if _, exists := m[i.InstanceID]; !exists {
				m[i.InstanceID] = i
			}
		}
	}
	for _, i := range m {
		union = append(union, i)
	}
	return
}

func (h *Handler) listInstances(filter dbmodel.InstanceFilter) ([]pkg.RuntimeDTO, int, int, error) {
	if slices.Contains(filter.States, dbmodel.InstanceDeprovisioned) {
		// try to list instances where deletion didn't successfully finish
		// entry in the Instances table still exists but has deletion timestamp and contains a list of incomplete steps
		deletionAttempted := true
		filter.DeletionAttempted = &deletionAttempted
		instances, instancesCount, instancesTotalCount, _ := h.instancesDb.List(filter)

		instancesArchived, instancesArchivedCount, instancesArchivedTotalCount, err := h.instancesArchivedDb.List(filter)
		if err != nil {
			return []pkg.RuntimeDTO{}, instancesArchivedCount, instancesArchivedTotalCount, err
		}

		// return union of all sets of instances
		instanceDTOs := []pkg.RuntimeDTO{}
		for _, i := range instances {
			dto, err := h.converter.NewDTO(i)
			if err != nil {
				return []pkg.RuntimeDTO{}, instancesCount, instancesTotalCount, err
			}
			instanceDTOs = append(instanceDTOs, dto)
		}
		archived := []pkg.RuntimeDTO{}
		for _, i := range instancesArchived {
			instance := h.InstanceFromInstanceArchived(i)
			dto, err := h.converter.NewDTO(instance)
			if err != nil {
				return archived, instancesArchivedCount, instancesArchivedTotalCount, err
			}
			dto.Status = pkg.RuntimeStatus{
				CreatedAt: i.ProvisioningStartedAt,
				DeletedAt: &i.LastDeprovisioningFinishedAt,
				Provisioning: &pkg.Operation{
					CreatedAt: i.ProvisioningStartedAt,
					UpdatedAt: i.ProvisioningFinishedAt,
					State:     string(i.ProvisioningState),
				},
				Deprovisioning: &pkg.Operation{
					UpdatedAt: i.LastDeprovisioningFinishedAt,
				},
			}
			archived = append(archived, dto)
		}
		instancesUnion := unionInstances(instanceDTOs, archived)
		return instancesUnion, instancesCount + instancesArchivedCount, instancesTotalCount + instancesArchivedTotalCount, nil
	}

	var result []pkg.RuntimeDTO
	instances, count, total, err := h.instancesDb.ListWithSubaccountState(filter)
	if err != nil {
		return []pkg.RuntimeDTO{}, 0, 0, err
	}
	for _, instance := range instances {
		dto, err := h.converter.NewDTO(instance.Instance)
		dto.BetaEnabled = instance.BetaEnabled
		dto.UsedForProduction = instance.UsedForProduction
		if err != nil {
			return []pkg.RuntimeDTO{}, 0, 0, err
		}
		result = append(result, dto)
	}
	return result, count, total, nil
}

func (h *Handler) InstanceFromInstanceArchived(archived internal.InstanceArchived) internal.Instance {
	return internal.Instance{
		InstanceID:                  archived.InstanceID,
		RuntimeID:                   archived.LastRuntimeID,
		GlobalAccountID:             archived.GlobalAccountID,
		SubscriptionGlobalAccountID: archived.SubscriptionGlobalAccountID,
		SubAccountID:                archived.SubaccountID,
		ServiceID:                   broker.KymaServiceID,
		ServiceName:                 broker.KymaServiceName,
		ServicePlanID:               archived.PlanID,
		ServicePlanName:             archived.PlanName,
		ProviderRegion:              archived.Region,
		CreatedAt:                   archived.ProvisioningStartedAt,
		Provider:                    pkg.CloudProvider(archived.Provider),
		Reconcilable:                false,

		InstanceDetails: internal.InstanceDetails{
			ShootName: archived.ShootName,
		},

		Parameters: internal.ProvisioningParameters{
			ErsContext: internal.ERSContext{
				UserID: archived.UserID(),
			},
			Parameters:     pkg.ProvisioningParametersDTO{},
			PlatformRegion: archived.SubaccountRegion,
		},
	}
}

func (h *Handler) GetRuntimes(w http.ResponseWriter, req *http.Request) {
	toReturn := make([]pkg.RuntimeDTO, 0)

	pageSize, page, err := pagination.ExtractPaginationConfigFromRequest(req, h.defaultMaxPage)
	if err != nil {
		h.logger.Warn(fmt.Sprintf("unable to extract pagination: %s", err.Error()))
		httputil.WriteErrorResponse(w, http.StatusBadRequest, fmt.Errorf("while getting query parameters: %w", err))
		return
	}
	filter := h.getFilters(req)
	filter.PageSize = pageSize
	filter.Page = page
	opDetail := getOpDetail(req)
	opsCount := getOpsCount(req)
	runtimeResourceConfig := getBoolParam(pkg.RuntimeConfigParam, req)
	bindings := getBoolParam(pkg.BindingsParam, req)
	actions := getBoolParam(pkg.ActionsParam, req)

	h.logger.Info("GetRuntimes executed",
		"url", sanitizeForLog(req.URL.RawQuery),
		"userAgent", sanitizeForLog(req.Header.Get("User-Agent")),
		"pageSize", pageSize,
		"page", page,
		"opDetail", sanitizeForLog(string(opDetail)),
		"opsCount", opsCount,
		"runtimeResourceConfig", runtimeResourceConfig,
		"bindings", bindings,
		"actions", actions,
		"globalAccountIDs", sanitizeSliceForLog(filter.GlobalAccountIDs),
		"subAccountIDs", sanitizeSliceForLog(filter.SubAccountIDs),
		"instanceIDs", sanitizeSliceForLog(filter.InstanceIDs),
		"runtimeIDs", sanitizeSliceForLog(filter.RuntimeIDs),
		"regions", sanitizeSliceForLog(filter.Regions),
		"shoots", sanitizeSliceForLog(filter.Shoots),
		"plans", sanitizeSliceForLog(filter.Plans),
		"states", filter.States,
		"suspended", filter.Suspended,
		"deletionAttempted", filter.DeletionAttempted,
		"withBindings", filter.BindingExists,
		"expired", filter.Expired,
	)

	instances, count, totalCount, err := h.listInstances(filter)
	if err != nil {
		h.logger.Warn(fmt.Sprintf("unable to fetch instances: %s", err.Error()))
		httputil.WriteErrorResponse(w, http.StatusInternalServerError, fmt.Errorf("while fetching instances: %s", err.Error()))
		return
	}

	for _, dto := range instances {

		switch opDetail {
		case pkg.AllOperation:
			err = h.addAllOperationsToRuntime(&dto, opsCount)
		case
			pkg.LastOperation:
			err = h.addLastOperationToRuntime(&dto)
		}
		if err != nil {
			h.logger.Warn(fmt.Sprintf("unable to set operations: %s", err.Error()))
			httputil.WriteErrorResponse(w, http.StatusInternalServerError, err)
			return
		}

		err = h.determineStatusModifiedAt(&dto)
		if err != nil {
			h.logger.Warn(fmt.Sprintf("unable to determine status: %s", err.Error()))
			httputil.WriteErrorResponse(w, http.StatusInternalServerError, err)
			return
		}

		if runtimeResourceConfig && dto.RuntimeID != "" {
			runtimeResourceName, runtimeNamespaceName := h.getRuntimeNamesFromLastOperation(dto)

			runtimeResourceObject := &unstructured.Unstructured{}
			runtimeResourceObject.SetGroupVersionKind(RuntimeResourceGVK())
			err = h.k8sClient.Get(context.Background(), client.ObjectKey{
				Namespace: runtimeNamespaceName,
				Name:      runtimeResourceName,
			}, runtimeResourceObject)
			switch {
			case errors.IsNotFound(err):
				h.logger.Info(fmt.Sprintf("Runtime resource (instanceID=%s, runtimeID=%s): is not found: %s", dto.InstanceID, dto.RuntimeID, err.Error()))
				dto.RuntimeConfig = nil
			case err != nil:
				h.logger.Warn(fmt.Sprintf("unable to get Runtime resource (instanceID=%s, runtimeID=%s): %s", dto.InstanceID, dto.RuntimeID, err.Error()))
				dto.RuntimeConfig = nil
			default:
				// remove managedFields from the object to reduce the size of the response
				_, ok := runtimeResourceObject.Object["metadata"].(map[string]interface{})
				if !ok {
					h.logger.Warn(fmt.Sprintf("unable to get Runtime resource metadata (instanceID=%s, runtimeID=%s): %s", dto.InstanceID, dto.RuntimeID, err.Error()))
					dto.RuntimeConfig = nil

				} else {
					delete(runtimeResourceObject.Object["metadata"].(map[string]interface{}), "managedFields")
					dto.RuntimeConfig = &runtimeResourceObject.Object
				}
			}

		}
		if bindings {
			err := h.addBindings(&dto)
			if err != nil {
				h.logger.Warn(fmt.Sprintf("unable to apply bindings: %s", err.Error()))
				httputil.WriteErrorResponse(w, http.StatusInternalServerError, err)
				return
			}
		}
		if actions {
			actions, err := h.actionsDb.ListActionsByInstanceID(dto.InstanceID)
			if err != nil {
				h.logger.Warn(fmt.Sprintf("unable to list actions: %s", err.Error()))
				httputil.WriteErrorResponse(w, http.StatusInternalServerError, err)
				return
			}
			dto.Actions = actions
		}

		toReturn = append(toReturn, dto)
	}

	runtimePage := pkg.RuntimesPage{
		Data:       toReturn,
		Count:      count,
		TotalCount: totalCount,
	}
	httputil.WriteResponse(w, http.StatusOK, runtimePage)
}

func (h *Handler) getRuntimeNamesFromLastOperation(dto pkg.RuntimeDTO) (string, string) {
	// TODO get rid of additional DB query - we have this info fetched from DB but it is tedious to pass it through
	op, err := h.operationsDb.GetLastOperation(dto.InstanceID)
	runtimeResourceName := steps.KymaRuntimeResourceNameFromID(dto.RuntimeID)
	runtimeNamespaceName := "kcp-system"
	if err != nil || op.RuntimeResourceName != "" {
		runtimeResourceName = op.RuntimeResourceName
	}
	if err != nil || op.KymaResourceNamespace != "" {
		runtimeNamespaceName = op.KymaResourceNamespace
	}
	return runtimeResourceName, runtimeNamespaceName
}

func (h *Handler) determineStatusModifiedAt(dto *pkg.RuntimeDTO) error {
	// Determine runtime modifiedAt timestamp based on the last operation of the runtime
	last, err := h.operationsDb.GetLastOperation(dto.InstanceID)
	if err != nil && !dberr.IsNotFound(err) {
		return fmt.Errorf("while fetching last operation for instance %s: %w", dto.InstanceID, err)
	}
	if last != nil {
		dto.Status.ModifiedAt = last.UpdatedAt
	}
	return nil
}

func (h *Handler) addAllOperationsToRuntime(dto *pkg.RuntimeDTO, opsCount int) error {
	operationsGroup, err := h.operationsDb.ListOperationsByInstanceIDGroupByType(dto.InstanceID)
	if err != nil && !dberr.IsNotFound(err) {
		return fmt.Errorf("while fetching operations for instance %s: %w", dto.InstanceID, err)
	}

	provOprs := operationsGroup.ProvisionOperations
	if len(provOprs) != 0 {
		firstProvOp := &provOprs[len(provOprs)-1]
		h.converter.ApplyProvisioningOperation(dto, firstProvOp)
		if len(provOprs) > 1 {
			h.converter.ApplyUnsuspensionOperations(dto, provOprs[:len(provOprs)-1])
		}
	}

	deprovOprs := operationsGroup.DeprovisionOperations
	var deprovOp *internal.Operation
	if len(deprovOprs) != 0 {
		for _, op := range deprovOprs {
			if !op.Temporary {
				deprovOp = &op
				break
			}
		}
	}
	h.converter.ApplyDeprovisioningOperation(dto, deprovOp)
	h.converter.ApplySuspensionOperations(dto, deprovOprs)

	uOprs := operationsGroup.UpdateOperations
	totalCount := len(uOprs)
	if opsCount > 0 && len(uOprs) > opsCount {
		uOprs = uOprs[0:opsCount]
	}
	h.converter.ApplyUpdateOperations(dto, uOprs, totalCount)

	ucOprs := operationsGroup.UpgradeClusterOperations
	ucTotalCount := len(ucOprs)
	if opsCount > 0 && len(ucOprs) > opsCount {
		ucOprs = ucOprs[:opsCount]
	}
	h.converter.ApplyUpgradingClusterOperations(dto, ucOprs, ucTotalCount)

	return nil
}

func (h *Handler) addLastOperationToRuntime(dto *pkg.RuntimeDTO) error {
	lastOp, err := h.operationsDb.GetLastOperation(dto.InstanceID)
	if err != nil {
		if dberr.IsNotFound(err) {
			h.logger.Info(fmt.Sprintf("No operations found for instance %s", dto.InstanceID))
			return nil
		}
		return fmt.Errorf("while fetching last operation instance %s: %w", dto.InstanceID, err)
	}

	switch lastOp.Type {
	case internal.OperationTypeProvision:
		allOps, err := h.operationsDb.ListOperationsByInstanceID(dto.InstanceID)
		if err != nil {
			return fmt.Errorf("while fetching provisioning operations for instance %s: %w", dto.InstanceID, err)
		}
		var provOps []internal.Operation
		for _, op := range allOps {
			if op.Type == internal.OperationTypeProvision {
				provOps = append(provOps, op)
			}
		}
		lastProvOp := &provOps[0]
		if len(provOps) > 1 {
			h.converter.ApplyUnsuspensionOperations(dto, []internal.Operation{*lastProvOp})
		} else {
			h.converter.ApplyProvisioningOperation(dto, lastProvOp)
		}

	case internal.OperationTypeDeprovision:
		if lastOp.Temporary {
			h.converter.ApplySuspensionOperations(dto, []internal.Operation{*lastOp})
		} else {
			h.converter.ApplyDeprovisioningOperation(dto, lastOp)
		}

	case internal.OperationTypeUpgradeCluster:
		h.converter.ApplyUpgradingClusterOperations(dto, []internal.Operation{*lastOp}, 1)

	case internal.OperationTypeUpdate:
		h.converter.ApplyUpdateOperations(dto, []internal.Operation{*lastOp}, 1)

	default:
		return fmt.Errorf("unsupported operation type: %s", lastOp.Type)
	}

	return nil
}

func (h *Handler) getFilters(req *http.Request) dbmodel.InstanceFilter {
	var filter dbmodel.InstanceFilter
	query := req.URL.Query()
	// For optional filter, zero value (nil) is fine if not supplied
	filter.GlobalAccountIDs = query[pkg.GlobalAccountIDParam]
	filter.SubAccountIDs = query[pkg.SubAccountIDParam]
	filter.InstanceIDs = query[pkg.InstanceIDParam]
	filter.RuntimeIDs = query[pkg.RuntimeIDParam]
	filter.Regions = query[pkg.RegionParam]
	filter.Shoots = query[pkg.ShootParam]
	filter.Plans = query[pkg.PlanParam]
	if v, exists := query[pkg.WithBindingsParam]; exists && checkIfLabelIsTrue(v[0]) {
		filter.BindingExists = ptr.Bool(true)
	}
	if v, exists := query[pkg.ExpiredParam]; exists && checkIfLabelIsTrue(v[0]) {
		filter.Expired = ptr.Bool(true)
	}
	states := query[pkg.StateParam]
	if len(states) == 0 {
		// By default if no state filters are specified, suspended/deprovisioned runtimes are still excluded.
		filter.States = append(filter.States, dbmodel.InstanceNotDeprovisioned)
	} else {
		allState := false
		for _, s := range states {
			switch pkg.State(s) {
			case pkg.StateSucceeded:
				filter.States = append(filter.States, dbmodel.InstanceSucceeded)
			case pkg.StateFailed:
				filter.States = append(filter.States, dbmodel.InstanceFailed)
			case pkg.StateError:
				filter.States = append(filter.States, dbmodel.InstanceError)
			case pkg.StateProvisioning:
				filter.States = append(filter.States, dbmodel.InstanceProvisioning)
			case pkg.StateDeprovisioning:
				filter.States = append(filter.States, dbmodel.InstanceDeprovisioning)
			case pkg.StateUpgrading:
				filter.States = append(filter.States, dbmodel.InstanceUpgrading)
			case pkg.StateUpdating:
				filter.States = append(filter.States, dbmodel.InstanceUpdating)
			case pkg.StateSuspended:
				suspended := true
				filter.Suspended = &suspended
			case pkg.StateDeprovisioned:
				filter.States = append(filter.States, dbmodel.InstanceDeprovisioned)
			case pkg.StateDeprovisionIncomplete:
				deletionAttempted := true
				filter.DeletionAttempted = &deletionAttempted
			case pkg.AllState:
				allState = true
			}
		}
		if allState {
			filter.States = nil
		}
	}

	return filter
}

func (h *Handler) addBindings(p *pkg.RuntimeDTO) error {
	bindings, err := h.bindingsDb.ListByInstanceID(p.InstanceID)
	if err != nil {
		return err
	}
	p.Bindings = make([]pkg.BindingDTO, 0, len(bindings))
	for _, b := range bindings {
		p.Bindings = append(p.Bindings, pkg.BindingDTO{
			ID:                b.ID,
			ExpirationSeconds: b.ExpirationSeconds,
			CreatedAt:         b.CreatedAt,
			ExpiresAt:         b.ExpiresAt,
			CreatedBy:         b.CreatedBy,
			KubeconfigExists:  len(b.Kubeconfig) > 0,
		})
	}

	return nil
}

func getOpDetail(req *http.Request) pkg.OperationDetail {
	opDetail := pkg.AllOperation
	opDetailParams := req.URL.Query()[pkg.OperationDetailParam]
	for _, p := range opDetailParams {
		opDetailParam := pkg.OperationDetail(p)
		switch opDetailParam {
		case pkg.AllOperation, pkg.LastOperation:
			opDetail = opDetailParam
		}
	}

	return opDetail
}

func getOpsCount(req *http.Request) int {
	vals := req.URL.Query()[pkg.OperationCountParam]
	if len(vals) == 0 {
		return defaultOperationCount
	}
	n, err := strconv.Atoi(vals[0])
	if err != nil || n < 0 {
		return defaultOperationCount
	}
	return n
}

// sanitizeForLog removes control characters (newlines, carriage returns, tabs, etc.)
// from a string to prevent log injection attacks.
func sanitizeForLog(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 0x20 && r != 0x7e {
			return r
		}
		return ' '
	}, s)
}

func sanitizeSliceForLog(ss []string) []string {
	result := make([]string, len(ss))
	for i, s := range ss {
		result[i] = sanitizeForLog(s)
	}
	return result
}

func getBoolParam(param string, req *http.Request) bool {
	requested := false
	params := req.URL.Query()[param]
	for _, p := range params {
		if checkIfLabelIsTrue(p) {
			requested = true
			break
		}
	}

	return requested
}

func RuntimeResourceGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{
		Group:   "infrastructuremanager.kyma-project.io",
		Version: "v1",
		Kind:    "Runtime",
	}
}
