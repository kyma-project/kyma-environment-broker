package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/kyma-project/kyma-environment-broker/common/gardener"
	"github.com/kyma-project/kyma-environment-broker/common/hyperscaler/rules"
	pkg "github.com/kyma-project/kyma-environment-broker/common/runtime"
	"github.com/kyma-project/kyma-environment-broker/internal"
	"github.com/kyma-project/kyma-environment-broker/internal/additionalproperties"
	"github.com/kyma-project/kyma-environment-broker/internal/blocklist"
	"github.com/kyma-project/kyma-environment-broker/internal/dashboard"
	"github.com/kyma-project/kyma-environment-broker/internal/hyperscalers"
	"github.com/kyma-project/kyma-environment-broker/internal/kubeconfig"
	"github.com/kyma-project/kyma-environment-broker/internal/provider/configuration"
	"github.com/kyma-project/kyma-environment-broker/internal/ptr"
	"github.com/kyma-project/kyma-environment-broker/internal/storage"
	"github.com/kyma-project/kyma-environment-broker/internal/storage/dberr"
	"github.com/kyma-project/kyma-environment-broker/internal/validator"
	"github.com/kyma-project/kyma-environment-broker/internal/whitelist"

	"github.com/google/uuid"
	"github.com/pivotal-cf/brokerapi/v12/domain"
	"github.com/pivotal-cf/brokerapi/v12/domain/apiresponses"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const planChangeMessage = "Plan change"

type ContextUpdateHandler interface {
	Handle(instance *internal.Instance, newCtx internal.ERSContext) (bool, error)
}

type UpdateEndpoint struct {
	config Config
	log    *slog.Logger

	instanceStorage                          storage.Instances
	contextUpdateHandler                     ContextUpdateHandler
	processingEnabled                        bool
	subaccountMovementEnabled                bool
	updateCustomResourcesLabelsOnAccountMove bool

	operationStorage storage.Operations
	actionStorage    storage.Actions

	updatingQueue Queue

	plansConfig PlansConfig

	dashboardConfig dashboard.Config
	kcBuilder       kubeconfig.KcBuilder

	kcpClient                   client.Client
	valuesProvider              ValuesProvider
	infrastructureManagerConfig InfrastructureManager

	schemaService   *SchemaService
	providerSpec    *configuration.ProviderSpec
	planSpec        *configuration.PlanSpecifications
	quotaClient     QuotaClient
	quotaWhitelist  whitelist.Set
	gvisorWhitelist whitelist.Set
	rulesService    *rules.RulesService
	gardenerClient  *gardener.Client
	factory         hyperscalers.Factory

	syncEmptyUpdateResponseEnabled bool
	operationBlocklist             blocklist.OperationBlocklist
}

func NewUpdate(cfg Config,
	db storage.BrokerStorage,
	ctxUpdateHandler ContextUpdateHandler,
	processingEnabled bool,
	subaccountMovementEnabled bool,
	updateCustomResourcesLabelsOnAccountMove bool,
	queue Queue,
	plansConfig PlansConfig,
	valuesProvider ValuesProvider,
	log *slog.Logger,
	dashboardConfig dashboard.Config,
	kcBuilder kubeconfig.KcBuilder,
	kcpClient client.Client,
	providerSpec *configuration.ProviderSpec,
	planSpec *configuration.PlanSpecifications,
	imConfig InfrastructureManager,
	schemaService *SchemaService,
	quotaClient QuotaClient,
	quotaWhitelist whitelist.Set,
	gvisorWhitelist whitelist.Set,
	rulesService *rules.RulesService,
	gardenerClient *gardener.Client,
	factory hyperscalers.Factory,
	operationBlocklist blocklist.OperationBlocklist,
) *UpdateEndpoint {
	return &UpdateEndpoint{
		config:                                   cfg,
		log:                                      log.With("service", "UpdateEndpoint"),
		instanceStorage:                          db.Instances(),
		contextUpdateHandler:                     ctxUpdateHandler,
		processingEnabled:                        processingEnabled,
		subaccountMovementEnabled:                subaccountMovementEnabled,
		updateCustomResourcesLabelsOnAccountMove: updateCustomResourcesLabelsOnAccountMove,
		operationStorage:                         db.Operations(),
		actionStorage:                            db.Actions(),
		updatingQueue:                            queue,
		plansConfig:                              plansConfig,
		dashboardConfig:                          dashboardConfig,
		kcBuilder:                                kcBuilder,
		kcpClient:                                kcpClient,
		valuesProvider:                           valuesProvider,
		infrastructureManagerConfig:              imConfig,
		schemaService:                            schemaService,
		providerSpec:                             providerSpec,
		planSpec:                                 planSpec,
		quotaClient:                              quotaClient,
		quotaWhitelist:                           quotaWhitelist,
		gvisorWhitelist:                          gvisorWhitelist,
		rulesService:                             rulesService,
		gardenerClient:                           gardenerClient,
		factory:                                  factory,
		syncEmptyUpdateResponseEnabled:           cfg.SyncEmptyUpdateResponseEnabled,
		operationBlocklist:                       operationBlocklist,
	}
}

// Update modifies an existing service instance
//
//	PATCH /v2/service_instances/{instance_id}
func (b *UpdateEndpoint) Update(ctx context.Context, instanceID string, details domain.UpdateDetails, asyncAllowed bool) (domain.UpdateServiceSpec, error) {
	logger := b.log.With("instanceID", instanceID)
	logger.Info(fmt.Sprintf("Updating instanceID: %s", instanceID))
	logger.Info(fmt.Sprintf("Updating asyncAllowed: %v", asyncAllowed))
	logger.Info(fmt.Sprintf("Plan ID: '%s'", details.PlanID))

	response, err := b.update(ctx, instanceID, details, asyncAllowed)
	if dberr.IsConflict(err) {
		logger.Warn("Update conflict, retrying")
		response, err = b.update(ctx, instanceID, details, asyncAllowed)
	}

	return response, err
}

func (b *UpdateEndpoint) update(ctx context.Context, instanceID string, details domain.UpdateDetails, asyncAllowed bool) (domain.UpdateServiceSpec, error) {
	logger := b.log.With("instanceID", instanceID)

	if len(details.RawParameters) > MaxRawParametersSize {
		return domain.UpdateServiceSpec{}, apiresponses.NewFailureResponse(
			fmt.Errorf("request parameters too large"), http.StatusBadRequest, "request parameters too large")
	}

	instance, err := b.instanceStorage.GetByID(instanceID)
	err = b.handleGetInstanceError(err, logger, instanceID)
	if err != nil {
		return domain.UpdateServiceSpec{}, err
	}

	logger.Info(fmt.Sprintf("Plan ID/Name: %s/%s", instance.ServicePlanID, AvailablePlans.GetPlanNameOrEmpty(PlanIDType(instance.ServicePlanID))))

	planName := AvailablePlans.GetPlanNameOrEmpty(PlanIDType(instance.ServicePlanID))
	if err := b.operationBlocklist.CheckUpdate(blocklist.OperationContext{PlanName: planName, GlobalAccountID: instance.GlobalAccountID}); err != nil {
		return domain.UpdateServiceSpec{}, apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
	}

	var ersContext internal.ERSContext
	err = json.Unmarshal(details.RawContext, &ersContext)
	if err != nil {
		logger.Error(fmt.Sprintf("unable to decode context: %s", err.Error()))
		return domain.UpdateServiceSpec{}, fmt.Errorf("unable to unmarshal context")
	}
	logger.Info(fmt.Sprintf("Global account ID: %s active: %s", instance.GlobalAccountID, ptr.BoolAsString(ersContext.Active)))
	logger.Info(fmt.Sprintf("Received context: %s", marshallRawContext(hideSensitiveDataFromRawContext(details.RawContext))))
	if b.config.MonitorAdditionalProperties {
		b.monitorAdditionalProperties(instanceID, ersContext, details.RawParameters)
	}
	// validation of incoming input
	if err := b.validateWithJsonSchemaValidator(details, instance); err != nil {
		return domain.UpdateServiceSpec{}, apiresponses.NewFailureResponse(err, http.StatusBadRequest, "validation failed")
	}

	if instance.IsExpired() {
		var expirationErr error
		if ersContext.GlobalAccountID == "" {
			expirationErr = apiresponses.NewFailureResponse(fmt.Errorf("cannot update an expired instance"), http.StatusBadRequest, "")
		}
		return domain.UpdateServiceSpec{}, expirationErr
	}

	lastProvisioningOperation, err := b.checkProvisioningState(instance, logger)
	if err != nil {
		return domain.UpdateServiceSpec{}, err
	}

	lastDeprovisioningOperation, err := b.operationStorage.GetLastOperationByTypesWithAllStates(instance.InstanceID, []internal.OperationType{internal.OperationTypeDeprovision})
	if err != nil && !dberr.IsNotFound(err) {
		logger.Error(fmt.Sprintf("cannot fetch deprovisioning for instance with ID: %s : %s", instance.InstanceID, err.Error()))
		return domain.UpdateServiceSpec{}, fmt.Errorf("unable to process the update")
	}
	if err == nil && !lastDeprovisioningOperation.Temporary {
		// deprovisioning found, and it is not a suspension, but real deprovisioning
		logger.Warn(fmt.Sprintf("Cannot process update, the instance has started deprovisioning process (operationID=%s)", lastDeprovisioningOperation.ID))
		return domain.UpdateServiceSpec{}, apiresponses.NewFailureResponse(fmt.Errorf("Unable to process an update of a deprovisioned instance"), http.StatusUnprocessableEntity, "")
	}

	if b.dashboardConfig.LandscapeURL != "" {
		instance.DashboardURL = fmt.Sprintf("%s/?kubeconfigID=%s", b.dashboardConfig.LandscapeURL, instanceID)
	}

	if b.processingEnabled {
		previousInstance := *instance
		if instance.Parameters.ErsContext.SMOperatorCredentials != nil {
			credsCopy := *instance.Parameters.ErsContext.SMOperatorCredentials
			previousInstance.Parameters.ErsContext.SMOperatorCredentials = &credsCopy
		}
		instance, suspendStatusChange, err := b.processContext(instance, details, lastProvisioningOperation, logger)
		if err != nil {
			return domain.UpdateServiceSpec{}, err
		}

		// NOTE: KEB currently can't process update parameters in one call along with context update
		// this block makes it that KEB ignores any parameters updates if context update changed suspension state
		if !suspendStatusChange && !instance.IsExpired() {
			return b.processUpdateParameters(ctx, &previousInstance, instance, details, lastProvisioningOperation, asyncAllowed, ersContext, logger)
		}
	}

	return domain.UpdateServiceSpec{
		IsAsync:       false,
		DashboardURL:  dashboard.ProvideURL(instance, lastProvisioningOperation),
		OperationData: "",
		Metadata: domain.InstanceMetadata{
			Labels: ResponseLabels(*instance, b.config.URL, b.kcBuilder),
		},
	}, nil
}

func (b *UpdateEndpoint) checkProvisioningState(instance *internal.Instance, logger *slog.Logger) (*internal.Operation, error) {
	lastProvisioningOperation, err := b.operationStorage.GetLastOperationByTypesWithAllStates(instance.InstanceID, []internal.OperationType{internal.OperationTypeProvision})
	if err != nil {
		logger.Error(fmt.Sprintf("cannot fetch provisioning lastProvisioningOperation for instance with ID: %s : %s", instance.InstanceID, err.Error()))
		return nil, fmt.Errorf("unable to process the update")
	}
	if lastProvisioningOperation.State == domain.Failed {
		return nil, apiresponses.NewFailureResponse(fmt.Errorf("Unable to process an update of a failed instance"), http.StatusUnprocessableEntity, "")
	}
	return lastProvisioningOperation, nil
}

func (b *UpdateEndpoint) handleGetInstanceError(err error, logger *slog.Logger, instanceID string) error {
	if err != nil && dberr.IsNotFound(err) {
		logger.Error(fmt.Sprintf("unable to get instance: %s", err.Error()))
		return apiresponses.NewFailureResponse(err, http.StatusNotFound, fmt.Sprintf("could not execute update for instanceID %s", instanceID))
	} else if err != nil {
		logger.Error(fmt.Sprintf("unable to get instance: %s", err.Error()))
		return fmt.Errorf("unable to get instance")
	}
	return nil
}

func (b *UpdateEndpoint) validateWithJsonSchemaValidator(details domain.UpdateDetails, instance *internal.Instance) error {
	if len(details.RawParameters) > 0 {
		planValidator, err := b.getJsonSchemaValidator(instance.Provider, instance.ServicePlanID, instance.Parameters.PlatformRegion)
		if err != nil {
			return fmt.Errorf("while creating plan validator: %w", err)
		}
		var rawParameters any
		if err = json.Unmarshal(details.RawParameters, &rawParameters); err != nil {
			return fmt.Errorf("while unmarshaling raw parameters: %w", err)
		}
		if err = planValidator.Validate(rawParameters); err != nil {
			return fmt.Errorf("while validating update parameters: %s", validator.FormatError(err))
		}
	}
	return nil
}

func shouldUpdate(instance *internal.Instance, details domain.UpdateDetails, ersContext internal.ERSContext) bool {
	return len(details.RawParameters) != 0 ||
		details.PlanID != instance.ServicePlanID ||
		ersContext.ERSUpdate()
}

func (b *UpdateEndpoint) processUpdateParameters(ctx context.Context, previousInstance, instance *internal.Instance, details domain.UpdateDetails, lastProvisioningOperation *internal.Operation, asyncAllowed bool, ersContext internal.ERSContext, logger *slog.Logger) (domain.UpdateServiceSpec, error) {
	if !shouldUpdate(instance, details, ersContext) {
		logger.Debug("Parameters not provided, skipping processing update parameters")
		return domain.UpdateServiceSpec{
			IsAsync:       false,
			DashboardURL:  dashboard.ProvideURL(instance, lastProvisioningOperation),
			OperationData: "",
			Metadata: domain.InstanceMetadata{
				Labels: ResponseLabels(*instance, b.config.URL, b.kcBuilder),
			},
		}, nil
	}
	// asyncAllowed needed, see https://github.com/openservicebrokerapi/servicebroker/blob/v2.16/spec.md#updating-a-service-instance
	if !asyncAllowed {
		return domain.UpdateServiceSpec{}, apiresponses.ErrAsyncRequired
	}

	params, err := b.unmarshalParams(details, logger)
	if err != nil {
		return domain.UpdateServiceSpec{}, err
	}
	if err := b.validateGvisorAccess(params, instance.GlobalAccountID); err != nil {
		return domain.UpdateServiceSpec{}, err
	}

	// TODO: remove once we implemented proper filtering of parameters - removing parameters that are not supported by the plan
	b.ZeroFieldsForTrialPlan(details, &params)

	providerValues, err := b.valuesProvider.ValuesForPlanAndParameters(instance.Parameters)
	if err != nil {
		logger.Error(fmt.Sprintf("unable to obtain dummyProvider values: %s", err.Error()))
		return domain.UpdateServiceSpec{}, fmt.Errorf("unable to process the request")
	}

	err = b.validateMachineType(ctx, providerValues, instance, params, logger, details, ersContext)
	if err != nil {
		return domain.UpdateServiceSpec{}, err
	}

	err = b.validateOIDC(params, instance, logger)
	if err != nil {
		return domain.UpdateServiceSpec{}, err
	}

	planID := instance.ServicePlanID
	if details.PlanID != "" {
		planID = details.PlanID
	}
	err = b.validateACL(params, planID, logger)
	if err != nil {
		return domain.UpdateServiceSpec{}, err
	}

	operationID := uuid.New().String()
	logger = logger.With("operationID", operationID)

	logger.Debug(fmt.Sprintf("creating update operation %v", params))
	operation := internal.NewUpdateOperation(operationID, instance, params)
	operation.ProviderValues = &providerValues
	operation.RawParameters = details.RawParameters
	// gate the BTP credentials sync step on whether this request actually supplied credentials,
	// not on the credentials inherited from the stored context
	operation.RequestedBTPCredentialsUpdate = ersContext.SMOperatorCredentials != nil

	if err := operation.ProvisioningParameters.Parameters.AutoScalerParameters.Validate(providerValues.DefaultAutoScalerMin, providerValues.DefaultAutoScalerMax); err != nil {
		logger.Error(fmt.Sprintf("invalid autoscaler parameters: %s", err.Error()))
		return domain.UpdateServiceSpec{}, apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
	}

	if params.AdditionalVolumeSizeGi != nil && *params.AdditionalVolumeSizeGi < 0 {
		err := fmt.Errorf("additionalVolumeSizeGi must be >= 0, got %d", *params.AdditionalVolumeSizeGi)
		return domain.UpdateServiceSpec{}, apiresponses.NewFailureResponse(err, http.StatusUnprocessableEntity, err.Error())
	}

	if params.AdditionalVolumeSizeGi != nil {
		planName := AvailablePlans.GetPlanNameOrEmpty(PlanIDType(planID))
		if !b.config.AdditionalVolumeSizeGIPlans.Contains(planName) {
			err := fmt.Errorf("additionalVolumeSizeGi is not available for plan %s", planName)
			return domain.UpdateServiceSpec{}, apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
		}
	}

	if err := validateIngressFiltering(operation.ProvisioningParameters, params.IngressFiltering, b.infrastructureManagerConfig.IngressFilteringPlans, logger); err != nil {
		return domain.UpdateServiceSpec{}, apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
	}

	if err := validateAuditLogAccessForPlan(planID, params.AuditLogAccess); err != nil {
		return domain.UpdateServiceSpec{}, apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
	}
	if err := validateAuditLogAccess(previousInstance, params.AuditLogAccess); err != nil {
		return domain.UpdateServiceSpec{}, apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
	}

	previouslyEnabled := previousInstance.Parameters.Parameters.AuditLogAccess != nil && *previousInstance.Parameters.Parameters.AuditLogAccess
	if err := validateAuditLogAccessAvailability(b.config.IsAuditLogAccessTemporaryNotAvailable, params.AuditLogAccess, previouslyEnabled); err != nil {
		return domain.UpdateServiceSpec{}, apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
	}

	operation.PreviousParameters = previousInstance.Parameters

	updateStorage, err := b.updateInstanceAndOperationParameters(instance, &params, &operation, details, ersContext, logger)
	if err != nil {
		return domain.UpdateServiceSpec{}, err
	}

	if len(updateStorage) > 0 {
		instance, err = b.instanceStorage.Update(*instance)
		if err != nil {
			params := strings.Join(updateStorage, ", ")
			logger.Warn(fmt.Sprintf("unable to update instance with new %v (%s)", params, err.Error()))
			return domain.UpdateServiceSpec{}, err
		}
		b.insertActionForPlanUpgrade(updateStorage, previousInstance, details, instance, logger)
	}

	if skipProcessing, lastOperation := b.shouldSkipNewOperation(previousInstance, instance, operation.RequestedBTPCredentialsUpdate, logger); skipProcessing {
		return b.responseWithoutNewOperation(instance, lastOperation, logger)
	}

	logger.Debug("Creating update operation in the database")
	if err = b.operationStorage.InsertOperation(operation); err != nil {
		return domain.UpdateServiceSpec{}, err
	}

	logger.Debug("Adding update operation to the processing queue")
	b.updatingQueue.Add(operationID)

	return domain.UpdateServiceSpec{
		IsAsync:       true,
		DashboardURL:  dashboard.ProvideURL(instance, lastProvisioningOperation),
		OperationData: operation.ID,
		Metadata: domain.InstanceMetadata{
			Labels: ResponseLabels(*instance, b.config.URL, b.kcBuilder),
		},
	}, nil
}

func (b *UpdateEndpoint) validateMachineType(ctx context.Context, providerValues internal.ProviderValues, instance *internal.Instance, params internal.UpdatingParametersDTO, logger *slog.Logger, details domain.UpdateDetails, ersContext internal.ERSContext) error {
	if IsExternalLicenseType(ersContext) {
		planName := AvailablePlans.GetPlanNameOrEmpty(PlanIDType(details.PlanID))
		if params.MachineType != nil && *params.MachineType != "" && b.planSpec.IsInternalOnlyMachine(planName, *params.MachineType) {
			message := fmt.Sprintf("Machine type %s is not available for your account. For details, please contact your sales representative.", *params.MachineType)
			return apiresponses.NewFailureResponse(fmt.Errorf("%s", message), http.StatusUnprocessableEntity, message)
		}
	}

	if !b.providerSpec.IsRegionSupported(pkg.CloudProviderFromString(providerValues.ProviderType), valueOfPtr(instance.Parameters.Parameters.Region), valueOfPtr(params.MachineType)) {
		message := fmt.Sprintf(
			"In the region %s, the machine type %s is not available, it is supported in the %v",
			valueOfPtr(instance.Parameters.Parameters.Region),
			valueOfPtr(params.MachineType),
			strings.Join(b.providerSpec.SupportedRegions(pkg.CloudProviderFromString(providerValues.ProviderType), valueOfPtr(params.MachineType)), ", "),
		)
		return apiresponses.NewFailureResponse(fmt.Errorf("%s", message), http.StatusBadRequest, message)
	}

	discoveredZones := map[string]int{}
	var err error
	if b.providerSpec.ZonesDiscovery(pkg.CloudProviderFromString(providerValues.ProviderType)) {
		discoveredZones, err = b.discoverZones(ctx, providerValues, params, logger, instance)
		if err != nil {
			return err
		}

		if params.MachineType != nil && discoveredZones[*params.MachineType] < providerValues.ZonesCount {
			message := fmt.Sprintf("In the %s, the %s machine type is not available in %v zones.", providerValues.Region, *params.MachineType, providerValues.ZonesCount)
			return apiresponses.NewFailureResponse(fmt.Errorf("%s", message), http.StatusUnprocessableEntity, message)
		}
	}

	if params.AdditionalWorkerNodePools != nil {
		if err := b.validateAdditionalWorkerPoolsParams(details, params, ersContext, instance, providerValues, discoveredZones); err != nil {
			return err
		}
	}

	return nil
}

func (b *UpdateEndpoint) validateOIDC(params internal.UpdatingParametersDTO, instance *internal.Instance, logger *slog.Logger) error {
	if params.OIDC.IsProvided() {
		if err := params.OIDC.Validate(instance.Parameters.Parameters.OIDC); err != nil {
			logger.Error(fmt.Sprintf("invalid OIDC parameters: %s", err.Error()))
			return apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
		}
	}
	return nil
}

func (b *UpdateEndpoint) validateGvisorAccess(params internal.UpdatingParametersDTO, globalAccountID string) error {
	enabled := gvisorToBool(params.Gvisor)
	for _, pool := range params.AdditionalWorkerNodePools {
		enabled = enabled || gvisorToBool(pool.Gvisor)
	}
	if enabled && whitelist.IsNotWhitelisted(globalAccountID, b.gvisorWhitelist) {
		return apiresponses.NewFailureResponse(errors.New(GvisorNotAvailableForAccountMsg), http.StatusBadRequest, GvisorNotAvailableForAccountMsg)
	}
	return nil
}

func validateAuditLogAccessForPlan(planID string, auditLogAccess *bool) error {
	if auditLogAccess != nil && (IsTrialPlan(planID) || IsFreemiumPlan(planID)) {
		planName := AvailablePlans.GetPlanNameOrEmpty(PlanIDType(planID))
		return fmt.Errorf("Audit Log Access is not available for %s plan.", planName)
	}
	return nil
}

func validateAuditLogAccess(previousInstance *internal.Instance, auditLogAccess *bool) error {
	if auditLogAccess != nil && !*auditLogAccess && previousInstance.Parameters.Parameters.AuditLogAccess != nil && *previousInstance.Parameters.Parameters.AuditLogAccess {
		return errors.New("Audit Log Access cannot be disabled once enabled.")
	}
	return nil
}

func validateAuditLogAccessAvailability(temporaryNotAvailable bool, auditLogAccess *bool, previouslyEnabled bool) error {
	if temporaryNotAvailable && auditLogAccess != nil && *auditLogAccess && !previouslyEnabled {
		return errors.New("auditLogAccess option is currently not available")
	}
	return nil
}

func (b *UpdateEndpoint) unmarshalParams(details domain.UpdateDetails, logger *slog.Logger) (internal.UpdatingParametersDTO, error) {
	var params internal.UpdatingParametersDTO
	if len(details.RawParameters) != 0 {
		err := json.Unmarshal(details.RawParameters, &params)
		if err != nil {
			logger.Error(fmt.Sprintf("unable to unmarshal parameters: %s", err.Error()))
			return internal.UpdatingParametersDTO{}, fmt.Errorf("unable to unmarshal parameters")
		}
		logger.Debug(fmt.Sprintf("Updating with params: %+v", params))
	}
	return params, nil
}
func (b *UpdateEndpoint) ZeroFieldsForTrialPlan(details domain.UpdateDetails, params *internal.UpdatingParametersDTO) {
	if details.PlanID == TrialPlanID {
		params.MachineType = nil
		params.AutoScalerMin = nil
		params.AutoScalerMax = nil
	}
}

func (b *UpdateEndpoint) validateACL(params internal.UpdatingParametersDTO, planID string, logger *slog.Logger) error {
	if !b.config.IsACLEnabledForPlanName(AvailablePlans.GetPlanNameOrEmpty(PlanIDType(planID))) && params.AccessControlList != nil {
		return apiresponses.NewFailureResponse(errors.New("AccessControlList is not supported for this plan"), http.StatusBadRequest, "AccessControlList is not supported for this plan")
	}

	return params.AccessControlList.Validate()
}

func (b *UpdateEndpoint) validateAdditionalWorkerPoolsParams(details domain.UpdateDetails, params internal.UpdatingParametersDTO, ersContext internal.ERSContext, instance *internal.Instance, providerValues internal.ProviderValues, discoveredZones map[string]int) error {
	if !supportsAdditionalWorkerNodePools(details.PlanID) {
		message := fmt.Sprintf("additional worker node pools are not supported for plan ID: %s", details.PlanID)
		return apiresponses.NewFailureResponse(fmt.Errorf("%s", message), http.StatusBadRequest, message)
	}

	if !AreNamesUnique(params.AdditionalWorkerNodePools) {
		message := "names of additional worker node pools must be unique"
		return apiresponses.NewFailureResponse(fmt.Errorf("%s", message), http.StatusBadRequest, message)
	}

	if IsExternalLicenseType(ersContext) {
		planName := AvailablePlans.GetPlanNameOrEmpty(PlanIDType(details.PlanID))
		if err := checkInternalOnlyMachinesUsage(b.planSpec, planName, params.AdditionalWorkerNodePools); err != nil {
			return apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
		}
	}

	if err := checkUnsupportedMachines(b.providerSpec, pkg.CloudProviderFromString(providerValues.ProviderType), valueOfPtr(instance.Parameters.Parameters.Region), params.AdditionalWorkerNodePools); err != nil {
		return apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
	}

	if err := checkAutoScalerConfiguration(params.AdditionalWorkerNodePools); err != nil {
		return apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
	}

	if err := checkTaintsConfiguration(params.AdditionalWorkerNodePools); err != nil {
		return apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
	}

	if err := checkLabelsConfiguration(params.AdditionalWorkerNodePools); err != nil {
		return apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
	}
	if err := checkAnnotationsConfiguration(params.AdditionalWorkerNodePools); err != nil {
		return apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
	}
	var raw struct {
		Pools json.RawMessage `json:"additionalWorkerNodePools"`
	}
	if jsonErr := json.Unmarshal(details.RawParameters, &raw); jsonErr == nil && raw.Pools != nil {
		if err := pkg.CheckDuplicateWorkerNodePoolKeys(raw.Pools); err != nil {
			return apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
		}
	}

	if err := checkHAZonesUnchanged(instance.Parameters.Parameters.AdditionalWorkerNodePools, params.AdditionalWorkerNodePools); err != nil {
		return apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
	}

	if err := checkAvailableZones(
		b.providerSpec,
		pkg.CloudProviderFromString(providerValues.ProviderType),
		params.AdditionalWorkerNodePools,
		providerValues.Region,
		b.providerSpec.ZonesDiscovery(pkg.CloudProviderFromString(providerValues.ProviderType)),
		discoveredZones,
	); err != nil {
		return apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
	}

	multiError := b.validateMachineTypeChange(params, details, instance)
	if multiError.IsError() {
		return apiresponses.NewFailureResponse(&multiError, http.StatusBadRequest, multiError.Error())
	}

	return nil
}

func (b *UpdateEndpoint) validateMachineTypeChange(params internal.UpdatingParametersDTO, details domain.UpdateDetails, instance *internal.Instance) pkg.MachineTypeMultiError {
	multiError := pkg.MachineTypeMultiError{}
	for _, additionalWorkerNodePool := range params.AdditionalWorkerNodePools {
		planName := AvailablePlans.GetPlanNameOrEmpty(PlanIDType(details.PlanID))
		if err := additionalWorkerNodePool.ValidateMachineTypeChange(instance.Parameters.Parameters.AdditionalWorkerNodePools, b.planSpec.RegularMachines(planName)); err != nil {
			multiError.Append(err)
		}
	}
	return multiError
}

func (b *UpdateEndpoint) insertActionForPlanUpgrade(updateStorage []string, previousInstance *internal.Instance, details domain.UpdateDetails, instance *internal.Instance, logger *slog.Logger) {
	if slices.Contains(updateStorage, planChangeMessage) {
		oldPlan := AvailablePlans.GetPlanNameOrEmpty(PlanIDType(previousInstance.ServicePlanID))
		newPlan := AvailablePlans.GetPlanNameOrEmpty(PlanIDType(details.PlanID))
		message := fmt.Sprintf("Plan updated from %s (PlanID: %s) to %s (PlanID: %s).", oldPlan, previousInstance.ServicePlanID, newPlan, details.PlanID)
		if err := b.actionStorage.InsertAction(
			pkg.PlanUpdateActionType,
			instance.InstanceID,
			message,
			previousInstance.ServicePlanID,
			details.PlanID,
		); err != nil {
			logger.Error(fmt.Sprintf("while inserting action %q with message %s for instance ID %s: %v", pkg.PlanUpdateActionType, message, instance.InstanceID, err))
		}
	}
}

func (b *UpdateEndpoint) discoverZones(ctx context.Context, providerValues internal.ProviderValues, params internal.UpdatingParametersDTO, logger *slog.Logger, instance *internal.Instance) (map[string]int, error) {
	var machineTypes []string
	if params.MachineType != nil {
		machineTypes = append(machineTypes, *params.MachineType)
	}
	for _, additionalWorkerNodePool := range params.AdditionalWorkerNodePools {
		machineTypes = append(machineTypes, additionalWorkerNodePool.MachineType)
	}

	discoveredZones, err := newHyperscalerClient(ctx, logger, b.rulesService, b.gardenerClient, b.factory, instance.Parameters, providerValues, machineTypes)
	if err != nil {
		logger.Error(fmt.Sprintf("unable to validate zones for %s: %s", providerValues.ProviderType, err))
		return nil, apiresponses.NewFailureResponse(errors.New(FailedToValidateZonesMsg), http.StatusBadRequest, FailedToValidateZonesMsg)
	}

	return discoveredZones, nil
}

func (b *UpdateEndpoint) shouldSkipNewOperation(previousInstance, currentInstance *internal.Instance, requestedBTPCredentialsUpdate bool, logger *slog.Logger) (bool, *internal.Operation) {
	if !b.syncEmptyUpdateResponseEnabled {
		return false, nil
	}
	// A request that carries sm_operator_credentials must always create an operation so the
	// cluster-side sap-btp-manager Secret is reconciled. The stored credentials matching the
	// request does not mean the Secret is in sync: an earlier sync may have deliberately skipped
	// it (skip-reconciliation label) or failed to write it. Resending the same credentials must
	// re-run the sync step rather than return a synchronous 200.
	if requestedBTPCredentialsUpdate {
		logger.Info("Request carries SM operator credentials, cannot skip new operation")
		return false, nil
	}
	// do not compare "Active" field
	previousInstance.Parameters.ErsContext.Active = currentInstance.Parameters.ErsContext.Active

	if !previousInstance.Parameters.IsEqual(currentInstance.Parameters) {
		logger.Info("Parameters changed, cannot skip new operation")
		if !reflect.DeepEqual(previousInstance.Parameters.ErsContext, currentInstance.Parameters.ErsContext) {
			logger.Info("Context changed")
		}
		if !reflect.DeepEqual(previousInstance.Parameters.Parameters, currentInstance.Parameters.Parameters) {
			logger.Info("Parameters changed")
		}
		return false, nil
	}
	if previousInstance.ServicePlanID != currentInstance.ServicePlanID {
		logger.Info("Plan changed, cannot skip new operation")
		return false, nil
	}
	if previousInstance.GlobalAccountID != currentInstance.GlobalAccountID {
		logger.Info("GlobalAccountID changed, cannot skip new operation")
		return false, nil
	}
	lastOperation, err := b.operationStorage.GetLastOperationWithAllStates(currentInstance.InstanceID)
	if err != nil {
		logger.Error(fmt.Sprintf("unable to get last operation: %s, cannot skip new operation", err.Error()))
		return false, nil
	}

	// if the last operation did not succeed, we cannot respond synchronously
	// Last change could fail, we cannot accept and response OK for next update which do the same.
	if lastOperation.State == domain.Failed {
		logger.Info(fmt.Sprintf("Last operation %s %s failed, cannot skip new operation", lastOperation.Type, lastOperation.ID))
		return false, lastOperation
	}

	return true, lastOperation
}

func (b *UpdateEndpoint) processContext(instance *internal.Instance, details domain.UpdateDetails, lastProvisioningOperation *internal.Operation, logger *slog.Logger) (*internal.Instance, bool, error) {
	var ersContext internal.ERSContext
	err := json.Unmarshal(details.RawContext, &ersContext)
	if err != nil {
		logger.Error(fmt.Sprintf("unable to decode context: %s", err.Error()))
		return nil, false, fmt.Errorf("unable to unmarshal context")
	}
	logger.Info(fmt.Sprintf("Global account ID: %s active: %s", instance.GlobalAccountID, ptr.BoolAsString(ersContext.Active)))

	lastOp, err := b.operationStorage.GetLastOperation(instance.InstanceID)
	if err != nil {
		logger.Error(fmt.Sprintf("unable to get last operation: %s", err.Error()))
		return nil, false, fmt.Errorf("failed to process ERS context")
	}

	// todo: remove the code below when we are sure the ERSContext contains required values.
	// This code is done because the PATCH request contains only some of fields and that requests made the ERS context empty in the past.
	existingSMOperatorCredentials := instance.Parameters.ErsContext.SMOperatorCredentials
	// snapshot the previous credentials by value before the merge below mutates them in place,
	// so the change detection can compare the new values against the previous ones
	var previousSMOperatorCredentials *internal.ServiceManagerOperatorCredentials
	if existingSMOperatorCredentials != nil {
		credsCopy := *existingSMOperatorCredentials
		previousSMOperatorCredentials = &credsCopy
	}
	instance.Parameters.ErsContext = lastProvisioningOperation.ProvisioningParameters.ErsContext
	// but do not change existing SM operator credentials
	instance.Parameters.ErsContext.SMOperatorCredentials = existingSMOperatorCredentials
	instance.Parameters.ErsContext.Active, err = b.extractActiveValue(instance.InstanceID, *lastProvisioningOperation)
	if err != nil {
		return nil, false, fmt.Errorf("unable to process the update")
	}
	instance.Parameters.ErsContext = internal.InheritMissingERSContext(instance.Parameters.ErsContext, lastOp.ProvisioningParameters.ErsContext)
	instance.Parameters.ErsContext = internal.UpdateInstanceERSContext(instance.Parameters.ErsContext, ersContext)

	changed, err := b.contextUpdateHandler.Handle(instance, ersContext)
	if err != nil {
		logger.Error(fmt.Sprintf("processing context updated failed: %s", err.Error()))
		return nil, changed, fmt.Errorf("unable to process the update")
	}

	//  copy the Active flag if set
	if ersContext.Active != nil {
		instance.Parameters.ErsContext.Active = ersContext.Active
	}

	needUpdateCustomResources := b.handleSubaccountMoveRequest(instance, ersContext, logger)

	newInstance, err := b.instanceStorage.Update(*instance)
	if err != nil {
		logger.Error(fmt.Sprintf("instance updated failed: %s", err.Error()))
		return nil, changed, err
	}
	// record the credentials-update action only after the change is persisted, so a failed or
	// conflicting Update does not leave a false audit record (and is not duplicated on retry)
	b.insertActionForSMCredentialsUpdateWhenChanged(newInstance.Parameters.ErsContext.SMOperatorCredentials, previousSMOperatorCredentials, newInstance.InstanceID, logger)

	if b.updateCustomResourcesLabelsOnAccountMove && needUpdateCustomResources {
		logger.Info("updating labels on related CRs")
		// update labels on related CRs, but only if account movement was successfully persisted and kept in database
		labeler := NewLabeler(b.kcpClient)
		err = labeler.UpdateLabels(newInstance.RuntimeID, newInstance.GlobalAccountID)
		if err != nil {
			logger.Error(fmt.Sprintf("unable to update global account label on CRs while doing account move: %s", err.Error()))
			response := apiresponses.NewFailureResponse(fmt.Errorf("Update CRs label failed"), http.StatusInternalServerError, err.Error())
			return newInstance, changed, response
		}
		logger.Info("labels updated")
	}

	return newInstance, changed, nil
}

func (b *UpdateEndpoint) insertActionForSMCredentialsUpdateWhenChanged(currentCreds, previousCreds *internal.ServiceManagerOperatorCredentials, instanceID string, logger *slog.Logger) {
	if currentCreds == nil {
		logger.Info(fmt.Sprintf("No new Service Manager credentials found for instance %s.", instanceID))
		return
	}

	if previousCreds == nil {
		logger.Info(fmt.Sprintf("No previous Service Manager credentials found for instance %s.", instanceID))
		return
	}
	// Only create an action for SM credentials update if there are changes in the credentials
	fieldsChanged := []string{}
	if previousCreds.ClientID != currentCreds.ClientID {
		fieldsChanged = append(fieldsChanged, "ClientID")
	}
	if previousCreds.ClientSecret != currentCreds.ClientSecret {
		fieldsChanged = append(fieldsChanged, "ClientSecret")
	}
	if previousCreds.ServiceManagerURL != currentCreds.ServiceManagerURL {
		fieldsChanged = append(fieldsChanged, "ServiceManagerURL")
	}
	if previousCreds.URL != currentCreds.URL {
		fieldsChanged = append(fieldsChanged, "URL")
	}
	if previousCreds.XSAppName != currentCreds.XSAppName {
		fieldsChanged = append(fieldsChanged, "XSAppName")
	}

	if len(fieldsChanged) != 0 {
		message := fmt.Sprintf("Service Manager credentials updated for instance %s. Fields changed: %v", instanceID, fieldsChanged)
		if err := b.actionStorage.InsertAction(
			pkg.SMCredentialsUpdateActionType,
			instanceID,
			message,
			"",
			"",
		); err != nil {
			logger.Error(fmt.Sprintf("while inserting action %q with message %s for instance ID %s: %v", pkg.SMCredentialsUpdateActionType, message, instanceID, err))
		}
	} else {
		logger.Info(fmt.Sprintf("No Service Manager credentials changed for instance %s.", instanceID))
	}

}

func (b *UpdateEndpoint) handleSubaccountMoveRequest(instance *internal.Instance, ersContext internal.ERSContext, logger *slog.Logger) bool {
	needUpdateCustomResources := false
	if b.subaccountMovementEnabled && (instance.GlobalAccountID != ersContext.GlobalAccountID && ersContext.GlobalAccountID != "") {
		message := fmt.Sprintf("Subaccount %s moved from Global Account %s to %s.", ersContext.SubAccountID, instance.GlobalAccountID, ersContext.GlobalAccountID)
		if err := b.actionStorage.InsertAction(
			pkg.SubaccountMovementActionType,
			instance.InstanceID,
			message,
			instance.GlobalAccountID,
			ersContext.GlobalAccountID,
		); err != nil {
			logger.Error(fmt.Sprintf("while inserting action %q with message %s for instance ID %s: %v", pkg.SubaccountMovementActionType, message, instance.InstanceID, err))
		}
		if instance.SubscriptionGlobalAccountID == "" {
			instance.SubscriptionGlobalAccountID = instance.GlobalAccountID
		}
		instance.GlobalAccountID = ersContext.GlobalAccountID
		needUpdateCustomResources = true
		logger.Info(fmt.Sprintf("Global account ID changed to: %s. need update labels", instance.GlobalAccountID))
	}
	return needUpdateCustomResources
}

func (b *UpdateEndpoint) extractActiveValue(id string, provisioning internal.Operation) (*bool, error) {
	deprovisioning, dErr := b.operationStorage.GetLastOperationByTypesWithAllStates(id, []internal.OperationType{internal.OperationTypeDeprovision})
	if dErr != nil && !dberr.IsNotFound(dErr) {
		b.log.Error(fmt.Sprintf("Unable to get deprovisioning operation for the instance %s to check the active flag: %s", id, dErr.Error()))
		return nil, dErr
	}
	// there was no deprovisioning in the past (any suspension)
	if deprovisioning == nil {
		return ptr.Bool(true), nil
	}

	return ptr.Bool(deprovisioning.CreatedAt.Before(provisioning.CreatedAt)), nil
}

func (b *UpdateEndpoint) getJsonSchemaValidator(provider pkg.CloudProvider, planID string, platformRegion string) (*jsonschema.Schema, error) {
	// colocateControlPlane is never enabled for update
	b.log.Info(fmt.Sprintf("region is: %s", platformRegion))

	plans := b.schemaService.Plans(b.plansConfig, platformRegion, provider)
	plan := plans[planID]

	return validator.NewFromSchema(plan.Schemas.Instance.Update.Parameters)
}

func (b *UpdateEndpoint) monitorAdditionalProperties(instanceID string, ersContext internal.ERSContext, rawParameters json.RawMessage) {
	var parameters internal.UpdatingParametersDTO
	decoder := json.NewDecoder(bytes.NewReader(rawParameters))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&parameters); err == nil {
		return
	}
	if err := insertRequest(instanceID, filepath.Join(b.config.AdditionalPropertiesPath, additionalproperties.UpdateRequestsFileName), ersContext, rawParameters); err != nil {
		b.log.Error(fmt.Sprintf("failed to save update request with additional properties: %v", err))
	}
}

func (b *UpdateEndpoint) responseWithoutNewOperation(instance *internal.Instance, lastOperation *internal.Operation, logger *slog.Logger) (domain.UpdateServiceSpec, error) {
	logger.Info("parameters did not change, skipping creation of an operation")
	instance.EmptyUpdates++
	_, err := b.instanceStorage.Update(*instance)
	if err != nil {
		// storing EmptyUpdates failed, but we can still return OK response
		logger.Error(fmt.Sprintf("unable to update instance: %s", err.Error()))
	}
	if lastOperation != nil && lastOperation.Type == internal.OperationTypeUpdate && lastOperation.State != domain.Succeeded {
		logger.Info(fmt.Sprintf("last operation (%s) was an update and did not finished yet, returning the existing operation ID", lastOperation.ID))
		return domain.UpdateServiceSpec{
			IsAsync:       true,
			DashboardURL:  instance.DashboardURL,
			OperationData: lastOperation.ID,
			Metadata: domain.InstanceMetadata{
				Labels: ResponseLabels(*instance, b.config.URL, b.kcBuilder),
			},
		}, nil
	}
	return domain.UpdateServiceSpec{
		IsAsync: false,
	}, nil
}

func (b *UpdateEndpoint) updateInstanceAndOperationParameters(instance *internal.Instance, params *internal.UpdatingParametersDTO, operation *internal.Operation, details domain.UpdateDetails, ersContext internal.ERSContext, logger *slog.Logger) ([]string, error) {
	var updateStorage []string
	if details.PlanID != "" && details.PlanID != instance.ServicePlanID {
		logger.Info(fmt.Sprintf("Plan change requested: %s -> %s", instance.ServicePlanID, details.PlanID))

		sourcePlanName := AvailablePlans.GetPlanNameOrEmpty(PlanIDType(instance.ServicePlanID))
		targetPlanName := AvailablePlans.GetPlanNameOrEmpty(PlanIDType(details.PlanID))

		if err := b.operationBlocklist.CheckPlanUpgrade(blocklist.OperationContext{PlanName: targetPlanName, GlobalAccountID: instance.GlobalAccountID}); err != nil {
			return nil, apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
		}

		err := b.isPlanChangePossible(instance, sourcePlanName, targetPlanName, logger, details, ersContext)
		if err != nil {
			return nil, err
		}

		logger.Info("Plan change accepted.")
		operation.UpdatedPlanID = details.PlanID
		operation.ProvisioningParameters.PlanID = details.PlanID
		instance.Parameters.PlanID = details.PlanID
		instance.ServicePlanID = details.PlanID
		instance.ServicePlanName = targetPlanName
		updateStorage = append(updateStorage, planChangeMessage)
	}

	if params.OIDC.IsProvided() && (params.OIDC.List != nil || (params.OIDC.OIDCConfigDTO != nil && !params.OIDC.OIDCConfigDTO.IsEmpty())) {
		instance.Parameters.Parameters.OIDC = params.OIDC
		updateStorage = append(updateStorage, "OIDC")
	}

	if params.IngressFiltering != nil {
		instance.Parameters.Parameters.IngressFiltering = params.IngressFiltering
		updateStorage = append(updateStorage, "Ingress Filtering")
	}

	if len(params.RuntimeAdministrators) != 0 {
		instance.Parameters.Parameters.RuntimeAdministrators = b.collectAdministrators(params)
		updateStorage = append(updateStorage, "Runtime Administrators")
	}

	if params.UpdateAutoScaler(&instance.Parameters.Parameters) {
		updateStorage = append(updateStorage, "Auto Scaler parameters")
	}

	if params.MachineType != nil && *params.MachineType != "" {
		instance.Parameters.Parameters.MachineType = params.MachineType
		updateStorage = append(updateStorage, "Machine type")
	}

	if params.AdditionalVolumeSizeGi != nil {
		instance.Parameters.Parameters.AdditionalVolumeSizeGi = params.AdditionalVolumeSizeGi
		updateStorage = append(updateStorage, "Additional Volume Gi")
	}

	if params.Gvisor != nil {
		instance.Parameters.Parameters.Gvisor = params.Gvisor
		updateStorage = append(updateStorage, "Gvisor")
	}

	if params.AuditLogAccess != nil {
		instance.Parameters.Parameters.AuditLogAccess = params.AuditLogAccess
		updateStorage = append(updateStorage, "Audit Log Access")
	}

	if supportsAdditionalWorkerNodePools(details.PlanID) && params.AdditionalWorkerNodePools != nil {
		instance.Parameters.Parameters.AdditionalWorkerNodePools = b.collectAdditionalWorkerPools(params)
		updateStorage = append(updateStorage, "Additional Worker Node Pools")
	}

	if params.AccessControlList != nil {
		instance.Parameters.Parameters.AccessControlList = params.AccessControlList
		updateStorage = append(updateStorage, "AccessControlList")
	}

	if params.Name != nil && *params.Name != "" {
		instance.Parameters.Parameters.Name = *params.Name
		updateStorage = append(updateStorage, "Cluster Name")
	}

	return updateStorage, nil
}

func (b *UpdateEndpoint) isPlanChangePossible(instance *internal.Instance, sourcePlanName string, targetPlanName string, logger *slog.Logger, details domain.UpdateDetails, ersContext internal.ERSContext) error {
	if !b.config.EnablePlanUpgrades || !b.planSpec.IsUpgradableBetween(sourcePlanName, targetPlanName) {
		logger.Info("Plan change not allowed.")
		errMsg := fmt.Sprintf("plan upgrade from %s (planID: %s) to %s (planID: %s) is not allowed", sourcePlanName, instance.ServicePlanID, targetPlanName, details.PlanID)
		return apiresponses.NewFailureResponse(fmt.Errorf("%s", errMsg), http.StatusBadRequest, errMsg)
	}

	if b.config.CheckQuotaLimit && whitelist.IsNotWhitelisted(ersContext.SubAccountID, b.quotaWhitelist) {
		if err := validateQuotaLimit(b.instanceStorage, b.quotaClient, ersContext.SubAccountID, details.PlanID, true); err != nil {
			return apiresponses.NewFailureResponse(err, http.StatusBadRequest, err.Error())
		}
	}
	return nil
}

func (b *UpdateEndpoint) collectAdministrators(params *internal.UpdatingParametersDTO) []string {
	newAdministrators := make([]string, 0, len(params.RuntimeAdministrators))
	newAdministrators = append(newAdministrators, params.RuntimeAdministrators...)
	return newAdministrators
}

func (b *UpdateEndpoint) collectAdditionalWorkerPools(params *internal.UpdatingParametersDTO) []pkg.AdditionalWorkerNodePool {
	newAdditionalWorkerNodePools := make([]pkg.AdditionalWorkerNodePool, 0, len(params.AdditionalWorkerNodePools))
	newAdditionalWorkerNodePools = append(newAdditionalWorkerNodePools, params.AdditionalWorkerNodePools...)
	return newAdditionalWorkerNodePools
}

func checkHAZonesUnchanged(currentAdditionalWorkerNodePools, newAdditionalWorkerNodePools []pkg.AdditionalWorkerNodePool) error {
	var poolsWithChangedHAZones []string
	for _, additionalWorkerNodePool := range newAdditionalWorkerNodePools {
		if !additionalWorkerNodePool.ValidateHAZonesUnchanged(currentAdditionalWorkerNodePools) {
			poolsWithChangedHAZones = append(poolsWithChangedHAZones, additionalWorkerNodePool.Name)
		}
	}

	if len(poolsWithChangedHAZones) == 0 {
		return nil
	}

	message := fmt.Sprintf("HA zones setting is permanent and cannot be changed for additional worker node pools: %s.", strings.Join(poolsWithChangedHAZones, ", "))
	return fmt.Errorf("%s", message)
}
