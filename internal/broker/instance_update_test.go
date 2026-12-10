package broker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kyma-project/kyma-environment-broker/common/hyperscaler/rules"
	pkg "github.com/kyma-project/kyma-environment-broker/common/runtime"
	"github.com/kyma-project/kyma-environment-broker/internal"
	"github.com/kyma-project/kyma-environment-broker/internal/additionalproperties"
	"github.com/kyma-project/kyma-environment-broker/internal/blocklist"
	"github.com/kyma-project/kyma-environment-broker/internal/broker"
	"github.com/kyma-project/kyma-environment-broker/internal/broker/automock"
	"github.com/kyma-project/kyma-environment-broker/internal/customresources"
	"github.com/kyma-project/kyma-environment-broker/internal/dashboard"
	"github.com/kyma-project/kyma-environment-broker/internal/fixture"
	kcMock "github.com/kyma-project/kyma-environment-broker/internal/kubeconfig/automock"
	"github.com/kyma-project/kyma-environment-broker/internal/provider"
	"github.com/kyma-project/kyma-environment-broker/internal/ptr"
	"github.com/kyma-project/kyma-environment-broker/internal/storage"
	"github.com/kyma-project/kyma-environment-broker/internal/whitelist"

	"github.com/google/uuid"
	"github.com/pivotal-cf/brokerapi/v12/domain"
	"github.com/pivotal-cf/brokerapi/v12/domain/apiresponses"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	additionalWorkerNodePools = `[{"name": "name-1", "machineType": "g6.xlarge", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`
	dashboardUrlRegex         = `^https:\/\/dashboard\.example\.com\/\?kubeconfigID=`
)

var dashboardConfig = dashboard.Config{LandscapeURL: "https://dashboard.example.com"}
var fakeKcpK8sClient = fake.NewClientBuilder().Build()
var imConfigFixture = broker.InfrastructureManager{
	UseSmallerMachineTypes: false,
	IngressFilteringPlans:  []string{"gcp", "azure", "aws"},
}

type handler struct {
	Instance   internal.Instance
	ersContext internal.ERSContext
}

func (h *handler) Handle(inst *internal.Instance, ers internal.ERSContext) (bool, error) {
	h.Instance = *inst
	h.ersContext = ers
	return false, nil
}

func TestUpdateEndpoint_UpdateSuspension(t *testing.T) {
	// given
	instance := internal.Instance{
		InstanceID:    instanceID,
		ServicePlanID: broker.TrialPlanID,
		Parameters: internal.ProvisioningParameters{
			PlanID: broker.TrialPlanID,
			ErsContext: internal.ERSContext{
				TenantID:        "",
				SubAccountID:    "",
				GlobalAccountID: "",
				Active:          nil,
			},
		},
	}
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	err = st.Operations().InsertOperation(fixProvisioningOperation("01"))
	require.NoError(t, err)
	err = st.Operations().InsertOperation(fixSuspensionOperation())
	require.NoError(t, err)
	err = st.Operations().InsertOperation(fixProvisioningOperation("02"))
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}
	svc := broker.NewUpdate(
		broker.Config{},
		st,
		handler,
		true,
		false,
		true,
		q,
		broker.PlansConfig{},
		nil,
		fixLogger(),
		dashboardConfig,
		kcBuilder,
		fakeKcpK8sClient,
		nil, nil, imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	// when
	response, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:       "",
		PlanID:          broker.TrialPlanID,
		RawParameters:   nil,
		PreviousValues:  domain.PreviousValues{},
		RawContext:      json.RawMessage("{\"active\":false}"),
		MaintenanceInfo: nil,
	}, true)
	require.NoError(t, err)

	// then

	assert.Equal(t, internal.ERSContext{
		Active: ptr.Bool(false),
	}, handler.ersContext)

	require.NotNil(t, handler.Instance.Parameters.ErsContext.Active)
	assert.True(t, *handler.Instance.Parameters.ErsContext.Active)
	assert.Len(t, response.Metadata.Labels, 1)

	inst, err := st.Instances().GetByID(instanceID)
	require.NoError(t, err)
	assert.False(t, *inst.Parameters.ErsContext.Active)
}

func TestUpdateEndpoint_UpdateOfExpiredTrial(t *testing.T) {
	// given
	instance := internal.Instance{
		InstanceID:    instanceID,
		ServicePlanID: broker.TrialPlanID,
		Parameters: internal.ProvisioningParameters{
			PlanID: broker.TrialPlanID,
			ErsContext: internal.ERSContext{
				TenantID:        "",
				SubAccountID:    "",
				GlobalAccountID: "",
				Active:          ptr.Bool(false),
			},
		},
		ExpiredAt: ptr.Time(time.Now()),
	}
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	err = st.Operations().InsertOperation(fixProvisioningOperation("01"))
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}
	svc := broker.NewUpdate(broker.Config{}, st, handler, true, false, true, q, broker.PlansConfig{},
		nil, fixLogger(),
		dashboardConfig, kcBuilder, fakeKcpK8sClient, nil, nil, imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	// when
	response, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:       "",
		PlanID:          broker.TrialPlanID,
		RawParameters:   json.RawMessage(`{"autoScalerMin": 3}`),
		PreviousValues:  domain.PreviousValues{},
		RawContext:      json.RawMessage("{\"active\":false}"),
		MaintenanceInfo: nil,
	}, true)

	// then
	assert.Error(t, err)
	assert.ErrorContains(t, err, "cannot update an expired instance")
	assert.IsType(t, err, &apiresponses.FailureResponse{}, "Updating returned error of unexpected type")
	apierr := err.(*apiresponses.FailureResponse)
	assert.Equal(t, apierr.ValidatedStatusCode(nil), http.StatusBadRequest, "Updating status code not matching")
	assert.False(t, response.IsAsync)
}

func TestUpgradePlan(t *testing.T) {
	// given
	instance := internal.Instance{
		InstanceID:    instanceID,
		ServicePlanID: broker.AWSPlanID,
		Parameters: internal.ProvisioningParameters{
			PlanID: broker.AWSPlanID,
			ErsContext: internal.ERSContext{
				TenantID:        "",
				SubAccountID:    "",
				GlobalAccountID: "",
			},
		},
	}
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	provisioningOperation := fixProvisioningOperation("01")
	provisioningOperation.ProvisioningParameters.PlanID = broker.AWSPlanID
	err = st.Operations().InsertOperation(provisioningOperation)
	require.NoError(t, err)
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}
	svc := broker.NewUpdate(broker.Config{
		EnablePlanUpgrades: true,
	}, st, &handler{}, true, false, true, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(),
		dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	t.Run("should fail when the upgrade is not allowed", func(t *testing.T) {
		// when
		response, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:      "",
			PlanID:         broker.GCPPlanID,
			RawParameters:  json.RawMessage("{}"),
			PreviousValues: domain.PreviousValues{},
			RawContext:     json.RawMessage("{}"),
		}, true)

		require.NotNil(t, err)
		assert.IsType(t, err, &apiresponses.FailureResponse{}, "Updating returned error of unexpected type")
		apierr := err.(*apiresponses.FailureResponse)
		assert.Equal(t, http.StatusBadRequest, apierr.ValidatedStatusCode(nil), "Updating status code not matching")
		assert.False(t, response.IsAsync)

	})

	t.Run("should allow Plan change", func(t *testing.T) {
		// when
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:      "",
			PlanID:         broker.BuildRuntimeAWSPlanID,
			RawParameters:  json.RawMessage("{}"),
			PreviousValues: domain.PreviousValues{},
			RawContext:     json.RawMessage("{}"),
		}, true)

		require.NoError(t, err)

		ops, err := st.Operations().ListOperationsByInstanceID(instanceID)
		require.NoError(t, err)
		var updateOperation internal.Operation
		for _, o := range ops {
			if o.Type == internal.OperationTypeUpdate {
				updateOperation = o
			}
		}
		require.NotNil(t, updateOperation, "Update operation should be found")
		assert.Equal(t, broker.BuildRuntimeAWSPlanID, updateOperation.UpdatedPlanID, "Plan ID should be updated to BuildRuntimeAWSPlanID")
		inst, err := st.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, broker.BuildRuntimeAWSPlanID, inst.ServicePlanID, "ServicePlanID should be updated to BuildRuntimeAWSPlanID")
	})
}

func TestUpdateEndpoint_UpdateAutoscalerParams(t *testing.T) {
	// given
	instance := internal.Instance{
		InstanceID:    instanceID,
		ServicePlanID: broker.AWSPlanID,
		Parameters: internal.ProvisioningParameters{
			PlanID: broker.AWSPlanID,
			ErsContext: internal.ERSContext{
				TenantID:        "",
				SubAccountID:    "",
				GlobalAccountID: "",
				Active:          ptr.Bool(false),
			},
		},
	}
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	provisioning := fixProvisioningOperation("01")
	provisioning.ProviderValues = &internal.ProviderValues{
		ProviderType: "aws",
	}
	err = st.Operations().InsertOperation(provisioning)
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))

	kcBuilder := &kcMock.KcBuilder{}
	svc := broker.NewUpdate(broker.Config{}, st, handler, true, false, true, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder,
		fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	t.Run("Should fail on invalid (too low) autoScalerMin and autoScalerMax", func(t *testing.T) {

		// when
		response, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AWSPlanID,
			RawParameters:   json.RawMessage(`{"autoScalerMin": 1, "autoScalerMax": 1}`),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"active\":false}"),
			MaintenanceInfo: nil,
		}, true)

		// then
		assert.ErrorContains(t, err, "while validating update parameters:")
		assert.IsType(t, err, &apiresponses.FailureResponse{}, "Updating returned error of unexpected type")
		apierr := err.(*apiresponses.FailureResponse)
		assert.Equal(t, apierr.ValidatedStatusCode(nil), http.StatusBadRequest, "Updating status code not matching")
		assert.False(t, response.IsAsync)
	})

	t.Run("Should fail on invalid autoScalerMin and autoScalerMax", func(t *testing.T) {

		// when
		response, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AWSPlanID,
			RawParameters:   json.RawMessage(`{"autoScalerMin": 4, "autoScalerMax": 3}`),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"active\":false}"),
			MaintenanceInfo: nil,
		}, true)

		// then
		assert.ErrorContains(t, err, "AutoScalerMax 3 should be larger than AutoScalerMin 4")
		assert.IsType(t, err, &apiresponses.FailureResponse{}, "Updating returned error of unexpected type")
		apierr := err.(*apiresponses.FailureResponse)
		assert.Equal(t, apierr.ValidatedStatusCode(nil), http.StatusBadRequest, "Updating status code not matching")
		assert.False(t, response.IsAsync)
	})

	t.Run("Should fail on invalid autoScalerMin and autoScalerMax and JSON validation should precede", func(t *testing.T) {

		// when
		response, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AWSPlanID,
			RawParameters:   json.RawMessage(`{"autoScalerMin": 2, "autoScalerMax": 1}`),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"active\":false}"),
			MaintenanceInfo: nil,
		}, true)

		// then
		assert.ErrorContains(t, err, "while validating update parameters:")
		assert.IsType(t, err, &apiresponses.FailureResponse{}, "Updating returned error of unexpected type")
		apierr := err.(*apiresponses.FailureResponse)
		assert.Equal(t, apierr.ValidatedStatusCode(nil), http.StatusBadRequest, "Updating status code not matching")
		assert.False(t, response.IsAsync)
	})
}

func TestUpdateEndpoint_UpdateUnsuspension(t *testing.T) {
	// given
	instance := internal.Instance{
		InstanceID:    instanceID,
		ServicePlanID: broker.TrialPlanID,
		Parameters: internal.ProvisioningParameters{
			PlanID: broker.TrialPlanID,
			ErsContext: internal.ERSContext{
				TenantID:        "",
				SubAccountID:    "",
				GlobalAccountID: "",
				Active:          nil,
			},
		},
	}
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	err = st.Operations().InsertOperation(fixProvisioningOperation("01"))
	require.NoError(t, err)
	err = st.Operations().InsertOperation(fixSuspensionOperation())
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}
	svc := broker.NewUpdate(broker.Config{}, st, handler, true, false, true, q, broker.PlansConfig{},
		nil, fixLogger(), dashboardConfig, kcBuilder,
		fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	// when
	_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:       "",
		PlanID:          broker.TrialPlanID,
		RawParameters:   nil,
		PreviousValues:  domain.PreviousValues{},
		RawContext:      json.RawMessage("{\"active\":true}"),
		MaintenanceInfo: nil,
	}, true)
	require.NoError(t, err)

	// then

	assert.Equal(t, internal.ERSContext{
		Active: ptr.Bool(true),
	}, handler.ersContext)

	require.NotNil(t, handler.Instance.Parameters.ErsContext.Active)
	assert.False(t, *handler.Instance.Parameters.ErsContext.Active)
}

func TestUpdateEndpoint_UpdateInstanceWithWrongActiveValue(t *testing.T) {
	// given
	instance := internal.Instance{
		InstanceID:    instanceID,
		ServicePlanID: broker.TrialPlanID,
		Parameters: internal.ProvisioningParameters{
			PlanID: broker.TrialPlanID,
			ErsContext: internal.ERSContext{
				TenantID:        "",
				SubAccountID:    "",
				GlobalAccountID: "",
				Active:          ptr.Bool(false),
			},
		},
	}
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	err = st.Operations().InsertOperation(fixProvisioningOperation("01"))
	require.NoError(t, err)
	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}
	svc := broker.NewUpdate(broker.Config{}, st, handler, true, false, true, q, broker.PlansConfig{},
		nil, fixLogger(), dashboardConfig, kcBuilder,
		fakeKcpK8sClient, nil, nil, imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	// when
	_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:       "",
		PlanID:          broker.TrialPlanID,
		RawParameters:   nil,
		PreviousValues:  domain.PreviousValues{},
		RawContext:      json.RawMessage("{\"active\":false}"),
		MaintenanceInfo: nil,
	}, true)
	require.NoError(t, err)

	// then
	assert.Equal(t, internal.ERSContext{
		Active: ptr.Bool(false),
	}, handler.ersContext)

	assert.True(t, *handler.Instance.Parameters.ErsContext.Active)
}

func TestUpdateEndpoint_UpdateNonExistingInstance(t *testing.T) {
	// given
	st := storage.NewMemoryStorage()
	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}

	svc := broker.NewUpdate(broker.Config{}, st, handler, true, false, true, q, broker.PlansConfig{},
		nil, fixLogger(), dashboardConfig, kcBuilder,
		fakeKcpK8sClient, nil, nil, imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	// when
	_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:       "",
		PlanID:          broker.TrialPlanID,
		RawParameters:   nil,
		PreviousValues:  domain.PreviousValues{},
		RawContext:      json.RawMessage("{\"active\":false}"),
		MaintenanceInfo: nil,
	}, true)

	// then
	assert.IsType(t, err, &apiresponses.FailureResponse{}, "Updating returned error of unexpected type")
	apierr := err.(*apiresponses.FailureResponse)
	assert.Equal(t, apierr.ValidatedStatusCode(nil), http.StatusNotFound, "Updating status code not matching")
}

func fixProvisioningOperation(id string) internal.Operation {
	provisioningOperation := fixture.FixProvisioningOperation(id, instanceID)
	provisioningOperation.ProviderValues = &internal.ProviderValues{
		ProviderType: "aws",
	}
	return provisioningOperation
}

func fixSuspensionOperation() internal.Operation {
	deprovisioningOperation := fixture.FixDeprovisioningOperation("id", instanceID)
	deprovisioningOperation.Temporary = true

	return deprovisioningOperation
}

func fixUpdateOperation(id string, state domain.LastOperationState) internal.Operation {
	op := fixture.FixOperation(id, instanceID, internal.OperationTypeUpdate)
	op.State = state
	return op
}

func TestUpdateEndpoint_UpdateGlobalAccountID(t *testing.T) {
	// given
	instance := internal.Instance{
		InstanceID:      instanceID,
		ServicePlanID:   broker.TrialPlanID,
		GlobalAccountID: "origin-account-id",
		Parameters: internal.ProvisioningParameters{
			PlanID: broker.TrialPlanID,
			ErsContext: internal.ERSContext{
				TenantID:        "",
				SubAccountID:    "",
				GlobalAccountID: "",
				Active:          nil,
			},
		},
	}
	newGlobalAccountID := "updated-account-id"
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	err = st.Operations().InsertOperation(fixProvisioningOperation("01"))
	require.NoError(t, err)
	err = st.Operations().InsertOperation(fixSuspensionOperation())
	require.NoError(t, err)
	err = st.Operations().InsertOperation(fixProvisioningOperation("02"))
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))

	kcBuilder := &kcMock.KcBuilder{}

	svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
		nil, fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, nil, nil, imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	// when
	response, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:       "",
		PlanID:          broker.TrialPlanID,
		RawParameters:   nil,
		PreviousValues:  domain.PreviousValues{},
		RawContext:      json.RawMessage("{\"globalaccount_id\":\"" + newGlobalAccountID + "\", \"active\":true}"),
		MaintenanceInfo: nil,
	}, true)
	require.NoError(t, err)

	// then
	inst, err := st.Instances().GetByID(instanceID)
	require.NoError(t, err)
	// Check if SubscriptionGlobalAccountID is not empty
	assert.NotEmpty(t, inst.SubscriptionGlobalAccountID)

	// Check if SubscriptionGlobalAccountID is now the same as GlobalAccountID
	assert.Equal(t, inst.GlobalAccountID, newGlobalAccountID)

	require.NotNil(t, handler.Instance.Parameters.ErsContext.Active)
	assert.True(t, *handler.Instance.Parameters.ErsContext.Active)
	assert.Len(t, response.Metadata.Labels, 1)
}

func TestUpdateEndpoint_UpdateFromOIDCObject(t *testing.T) {
	// given
	instance := fixture.FixInstance(instanceID)
	instance.Parameters.Parameters.OIDC = &pkg.OIDCConnectDTO{
		OIDCConfigDTO: &pkg.OIDCConfigDTO{
			ClientID:       "client-id",
			GroupsClaim:    "groups",
			IssuerURL:      "https://test.local",
			SigningAlgs:    []string{"RS256"},
			UsernameClaim:  "email",
			UsernamePrefix: "-",
		},
	}
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	provisioning := fixProvisioningOperation("provisioning01")
	provisioning.ProviderValues = &internal.ProviderValues{
		ProviderType: "aws",
	}
	err = st.Operations().InsertOperation(provisioning)
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}
	kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.com", nil)

	svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	t.Run("Should accept update to OIDC object", func(t *testing.T) {
		// given
		oidcParams := `"clientID":"updated-client","groupsClaim":"groups","issuerURL":"https://test.com","signingAlgs":["RS256"],"usernameClaim":"email","usernamePrefix":"-"`

		// when
		response, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AzurePlanID,
			RawParameters:   json.RawMessage("{\"oidc\":{" + oidcParams + "}}"),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
			MaintenanceInfo: nil,
		}, true)
		require.NoError(t, err)
		operation, err := st.Operations().GetOperationByID(response.OperationData)

		// then
		require.NoError(t, err)
		assert.Equal(t, &pkg.OIDCConfigDTO{
			ClientID:       "updated-client",
			GroupsClaim:    "groups",
			IssuerURL:      "https://test.com",
			SigningAlgs:    []string{"RS256"},
			UsernameClaim:  "email",
			UsernamePrefix: "-",
		}, operation.ProvisioningParameters.Parameters.OIDC.OIDCConfigDTO)
	})

	t.Run("Should accept update to OIDC list", func(t *testing.T) {
		// given
		oidcParams := `"clientID":"updated-client","groupsClaim":"groups","issuerURL":"https://test.com","signingAlgs":["RS256"],"usernameClaim":"email","usernamePrefix":"-","groupsPrefix":"-","requiredClaims":[]`

		// when
		response, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AzurePlanID,
			RawParameters:   json.RawMessage("{\"oidc\":{ \"list\":[{" + oidcParams + "}]}}"),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
			MaintenanceInfo: nil,
		}, true)
		require.NoError(t, err)
		operation, err := st.Operations().GetOperationByID(response.OperationData)

		// then
		require.NoError(t, err)
		assert.Equal(t, pkg.OIDCConfigDTO{
			ClientID:       "updated-client",
			GroupsClaim:    "groups",
			IssuerURL:      "https://test.com",
			SigningAlgs:    []string{"RS256"},
			UsernameClaim:  "email",
			UsernamePrefix: "-",
			GroupsPrefix:   "-",
			RequiredClaims: []string{},
		}, operation.ProvisioningParameters.Parameters.OIDC.List[0])
	})
	t.Run("Should accept update to empty OIDC list", func(t *testing.T) {
		// when
		response, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AzurePlanID,
			RawParameters:   json.RawMessage("{\"oidc\":{ \"list\":[]}}"),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
			MaintenanceInfo: nil,
		}, true)
		require.NoError(t, err)
		operation, err := st.Operations().GetOperationByID(response.OperationData)

		// then
		require.NoError(t, err)
		assert.Len(t, operation.ProvisioningParameters.Parameters.OIDC.List, 0)
	})
}

func TestUpdateEndpoint_UpdateFromOIDCList(t *testing.T) {
	// given
	instance := fixture.FixInstance(instanceID)
	instance.Parameters.Parameters.OIDC = &pkg.OIDCConnectDTO{
		List: []pkg.OIDCConfigDTO{
			{
				ClientID:       "client-id",
				GroupsClaim:    "groups",
				IssuerURL:      "https://test.local",
				SigningAlgs:    []string{"RS256"},
				UsernameClaim:  "email",
				UsernamePrefix: "-",
			},
		},
	}
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	provisioning := fixProvisioningOperation("provisioning01")
	provisioning.ProviderValues = &internal.ProviderValues{
		ProviderType: "aws",
	}
	err = st.Operations().InsertOperation(provisioning)
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}
	kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.com", nil)

	svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	t.Run("Should reject update to OIDC object", func(t *testing.T) {
		// given
		oidcParams := `"clientID":"updated-client","groupsClaim":"groups","issuerURL":"https://test.com","signingAlgs":["RS256"],"usernameClaim":"email","usernamePrefix":"-"`

		// when
		_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AzurePlanID,
			RawParameters:   json.RawMessage("{\"oidc\":{" + oidcParams + "}}"),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
			MaintenanceInfo: nil,
		}, true)

		// then
		assert.EqualError(t, err, "an object OIDC cannot be used because the instance OIDC configuration uses a list")
	})
	t.Run("Should accept update to OIDC list", func(t *testing.T) {
		// given
		oidcParams := `"clientID":"updated-client","groupsClaim":"groups","issuerURL":"https://test.com","signingAlgs":["RS256"],"usernameClaim":"email","usernamePrefix":"-","groupsPrefix":"-","requiredClaims":[]`

		// when
		response, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AzurePlanID,
			RawParameters:   json.RawMessage("{\"oidc\":{ \"list\":[{" + oidcParams + "}]}}"),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
			MaintenanceInfo: nil,
		}, true)
		require.NoError(t, err)
		operation, err := st.Operations().GetOperationByID(response.OperationData)

		// then
		require.NoError(t, err)
		assert.Equal(t, pkg.OIDCConfigDTO{
			ClientID:       "updated-client",
			GroupsClaim:    "groups",
			IssuerURL:      "https://test.com",
			SigningAlgs:    []string{"RS256"},
			UsernameClaim:  "email",
			UsernamePrefix: "-",
			GroupsPrefix:   "-",
			RequiredClaims: []string{},
		}, operation.ProvisioningParameters.Parameters.OIDC.List[0])
	})
	t.Run("Should accept update to empty OIDC list", func(t *testing.T) {
		// when
		response, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AzurePlanID,
			RawParameters:   json.RawMessage("{\"oidc\":{ \"list\":[]}}"),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
			MaintenanceInfo: nil,
		}, true)
		require.NoError(t, err)
		operation, err := st.Operations().GetOperationByID(response.OperationData)

		// then
		require.NoError(t, err)
		assert.Len(t, operation.ProvisioningParameters.Parameters.OIDC.List, 0)
	})
}

func TestUpdateAdditionalWorkerNodePools(t *testing.T) {
	for tn, tc := range map[string]struct {
		additionalWorkerNodePools string
		expectedError             bool
		labelsAnnotationsEnabled  bool
	}{
		"Valid additional worker node pools": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}, {"name": "name-2", "machineType": "m6i.large", "haZones": false, "autoScalerMin": 1, "autoScalerMax": 20}]`,
			expectedError:             false,
		},
		"Valid taints": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20, "taints": [{"key": "dedicated", "value": "gpu", "effect": "NoSchedule"}, {"key": "spot", "value": "true", "effect": "PreferNoSchedule"}]}]`,
			expectedError:             false,
		},
		"Valid taints with duplicate key and different effect": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20, "taints": [{"key": "dedicated", "value": "gpu", "effect": "NoSchedule"}, {"key": "dedicated", "value": "gpu", "effect": "NoExecute"}]}]`,
			expectedError:             false,
		},
		"Empty taint key": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20, "taints": [{"key": "", "value": "gpu", "effect": "NoSchedule"}]}]`,
			expectedError:             true,
		},
		"Empty taint object": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20, "taints": [{}]}]`,
			expectedError:             true,
		},
		"Invalid taint effect": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20, "taints": [{"key": "dedicated", "value": "gpu", "effect": "InvalidEffect"}]}]`,
			expectedError:             true,
		},
		"Duplicate taint key and effect": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20, "taints": [{"key": "dedicated", "value": "gpu", "effect": "NoSchedule"}, {"key": "dedicated", "value": "other", "effect": "NoSchedule"}]}]`,
			expectedError:             true,
		},
		"Empty additional worker node pools": {
			additionalWorkerNodePools: `[]`,
			expectedError:             false,
		},
		"Empty name": {
			additionalWorkerNodePools: `[{"name": "", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             true,
		},
		"Missing name": {
			additionalWorkerNodePools: `[{"machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             true,
		},
		"Not unique names": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}, {"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             true,
		},
		"Empty machine type": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             true,
		},
		"Missing machine type": {
			additionalWorkerNodePools: `[{"name": "name-1", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             true,
		},
		"Missing HA zones": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             true,
		},
		"Missing autoScalerMin": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMax": 3}]`,
			expectedError:             true,
		},
		"Missing autoScalerMax": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 20}]`,
			expectedError:             true,
		},
		"AutoScalerMin smaller than 3 when HA zones are enabled": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 2, "autoScalerMax": 300}]`,
			expectedError:             true,
		},
		"AutoScalerMax bigger than 300": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 301}]`,
			expectedError:             true,
		},
		"AutoScalerMin bigger than autoScalerMax": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 20, "autoScalerMax": 3}]`,
			expectedError:             true,
		},
		"Name contains capital letter": {
			additionalWorkerNodePools: `[{"name": "workerName", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             true,
		},
		"Name starts with hyphen": {
			additionalWorkerNodePools: `[{"name": "-name", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             true,
		},
		"Name ends with hyphen": {
			additionalWorkerNodePools: `[{"name": "name-", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             true,
		},
		"Name longer than 15 characters": {
			additionalWorkerNodePools: `[{"name": "aaaaaaaaaaaaaaaa", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             true,
		},
		"Duplicate label key": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20, "labels": {"env": "prod", "env": "dev"}}]`,
			expectedError:             true,
			labelsAnnotationsEnabled:  true,
		},
		"Duplicate annotation key": {
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20, "annotations": {"cc": "123", "cc": "456"}}]`,
			expectedError:             true,
			labelsAnnotationsEnabled:  true,
		},
	} {
		t.Run(tn, func(t *testing.T) {
			// given
			instance := fixture.FixInstance(instanceID)
			instance.ServicePlanID = broker.AWSPlanID
			st := storage.NewMemoryStorage()
			err := st.Instances().Insert(instance)
			require.NoError(t, err)
			err = st.Operations().InsertOperation(fixProvisioningOperation("provisioning01"))
			require.NoError(t, err)

			handler := &handler{}
			q := &automock.Queue{}
			q.On("Add", mock.AnythingOfType("string"))

			kcBuilder := &kcMock.KcBuilder{}
			kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.com", nil)

			svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
				fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

			// when
			_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
				ServiceID:       "",
				PlanID:          broker.AWSPlanID,
				RawParameters:   json.RawMessage("{\"additionalWorkerNodePools\":" + tc.additionalWorkerNodePools + "}"),
				PreviousValues:  domain.PreviousValues{},
				RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
				MaintenanceInfo: nil,
			}, true)

			// then
			assert.Equal(t, tc.expectedError, err != nil)
		})
	}
}

func TestHAZones(t *testing.T) {
	t.Run("should fail when attempting to disable HA zones for existing additional worker node pool", func(t *testing.T) {
		// given
		instance := fixture.FixInstance(instanceID)
		instance.ServicePlanID = broker.AWSPlanID
		instance.Parameters.Parameters.AdditionalWorkerNodePools = []pkg.AdditionalWorkerNodePool{
			{
				Name:          "name-1",
				MachineType:   "m6i.large",
				HAZones:       true,
				AutoScalerMin: 3,
				AutoScalerMax: 20,
			},
		}
		st := storage.NewMemoryStorage()
		err := st.Instances().Insert(instance)
		require.NoError(t, err)
		err = st.Operations().InsertOperation(fixProvisioningOperation("provisioning01"))
		require.NoError(t, err)

		handler := &handler{}
		q := &automock.Queue{}
		q.On("Add", mock.AnythingOfType("string"))

		kcBuilder := &kcMock.KcBuilder{}

		svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
			fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

		// when
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AWSPlanID,
			RawParameters:   json.RawMessage(`{"additionalWorkerNodePools": [{"name": "name-1", "machineType": "m6i.large", "haZones": false, "autoScalerMin": 3, "autoScalerMax": 20}]}`),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
			MaintenanceInfo: nil,
		}, true)

		// then
		assert.EqualError(t, err, "HA zones setting is permanent and cannot be changed for additional worker node pools: name-1.")
	})

	t.Run("should fail when attempting to enable HA zones for existing additional worker node pool", func(t *testing.T) {
		// given
		instance := fixture.FixInstance(instanceID)
		instance.ServicePlanID = broker.AWSPlanID
		instance.Parameters.Parameters.AdditionalWorkerNodePools = []pkg.AdditionalWorkerNodePool{
			{
				Name:          "name-1",
				MachineType:   "m6i.large",
				HAZones:       false,
				AutoScalerMin: 3,
				AutoScalerMax: 20,
			},
		}
		st := storage.NewMemoryStorage()
		err := st.Instances().Insert(instance)
		require.NoError(t, err)
		err = st.Operations().InsertOperation(fixProvisioningOperation("provisioning01"))
		require.NoError(t, err)

		handler := &handler{}
		q := &automock.Queue{}
		q.On("Add", mock.AnythingOfType("string"))

		kcBuilder := &kcMock.KcBuilder{}

		svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
			fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

		// when
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AWSPlanID,
			RawParameters:   json.RawMessage(`{"additionalWorkerNodePools": [{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]}`),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
			MaintenanceInfo: nil,
		}, true)

		// then
		assert.EqualError(t, err, "HA zones setting is permanent and cannot be changed for additional worker node pools: name-1.")
	})

	t.Run("should fail when attempting to change HA zones for existing additional worker node pools", func(t *testing.T) {
		// given
		instance := fixture.FixInstance(instanceID)
		instance.ServicePlanID = broker.AWSPlanID
		instance.Parameters.Parameters.AdditionalWorkerNodePools = []pkg.AdditionalWorkerNodePool{
			{
				Name:          "name-1",
				MachineType:   "m6i.large",
				HAZones:       false,
				AutoScalerMin: 3,
				AutoScalerMax: 20,
			},
			{
				Name:          "name-2",
				MachineType:   "m6i.large",
				HAZones:       false,
				AutoScalerMin: 3,
				AutoScalerMax: 20,
			},
			{
				Name:          "name-3",
				MachineType:   "m6i.large",
				HAZones:       true,
				AutoScalerMin: 3,
				AutoScalerMax: 20,
			},
		}
		st := storage.NewMemoryStorage()
		err := st.Instances().Insert(instance)
		require.NoError(t, err)
		err = st.Operations().InsertOperation(fixProvisioningOperation("provisioning01"))
		require.NoError(t, err)

		handler := &handler{}
		q := &automock.Queue{}
		q.On("Add", mock.AnythingOfType("string"))

		kcBuilder := &kcMock.KcBuilder{}

		svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
			fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

		// when
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AWSPlanID,
			RawParameters:   json.RawMessage(`{"additionalWorkerNodePools": [{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}, {"name": "name-2", "machineType": "m6i.large", "haZones": false, "autoScalerMin": 3, "autoScalerMax": 20}, {"name": "name-3", "machineType": "m6i.large", "haZones": false, "autoScalerMin": 3, "autoScalerMax": 20}]}`),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
			MaintenanceInfo: nil,
		}, true)

		// then
		assert.EqualError(t, err, "HA zones setting is permanent and cannot be changed for additional worker node pools: name-1, name-3.")
	})
}

func TestUpdateAdditionalWorkerNodePoolsForUnsupportedPlans(t *testing.T) {
	for tn, tc := range map[string]struct {
		planID string
	}{
		"Trial": {
			planID: broker.TrialPlanID,
		},
		"Free": {
			planID: broker.FreemiumPlanID,
		},
	} {
		t.Run(tn, func(t *testing.T) {
			// given
			instance := fixture.FixInstance(instanceID)
			instance.ServicePlanID = tc.planID
			st := storage.NewMemoryStorage()
			err := st.Instances().Insert(instance)
			require.NoError(t, err)
			err = st.Operations().InsertOperation(fixProvisioningOperation("provisioning01"))
			require.NoError(t, err)

			handler := &handler{}
			q := &automock.Queue{}
			q.On("Add", mock.AnythingOfType("string"))

			kcBuilder := &kcMock.KcBuilder{}

			svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
				fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

			additionalWorkerNodePools := `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`

			// when
			_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
				ServiceID:       "",
				PlanID:          tc.planID,
				RawParameters:   json.RawMessage("{\"additionalWorkerNodePools\":" + additionalWorkerNodePools + "}"),
				PreviousValues:  domain.PreviousValues{},
				RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
				MaintenanceInfo: nil,
			}, true)

			// then
			assert.EqualError(t, err, fmt.Sprintf("additional worker node pools are not supported for plan ID: %s", tc.planID))
		})
	}
}

func TestUpdateEndpoint_UpdateWithEnabledDashboard(t *testing.T) {
	// given
	instance := internal.Instance{
		InstanceID:    instanceID,
		ServicePlanID: broker.TrialPlanID,
		Parameters: internal.ProvisioningParameters{
			PlanID: broker.TrialPlanID,
			ErsContext: internal.ERSContext{
				TenantID:        "",
				SubAccountID:    "",
				GlobalAccountID: "",
				Active:          nil,
			},
		},
		DashboardURL: "https://console.cd6e47b.example.com",
	}
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	err = st.Operations().InsertOperation(fixProvisioningOperation("01"))
	require.NoError(t, err)
	// st.Operations().InsertDeprovisioningOperation(fixSuspensionOperation())
	// st.Operations().InsertOperation(fixProvisioningOperation("02"))

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))

	kcBuilder := &kcMock.KcBuilder{}
	svc := broker.NewUpdate(broker.Config{}, st, handler, true, false, true, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})
	createFakeCRs(t)
	// when
	response, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:       "",
		PlanID:          broker.TrialPlanID,
		RawParameters:   nil,
		PreviousValues:  domain.PreviousValues{},
		RawContext:      json.RawMessage("{\"active\":false}"),
		MaintenanceInfo: nil,
	}, true)
	require.NoError(t, err)

	// then
	inst, err := st.Instances().GetByID(instanceID)
	require.NoError(t, err)

	// check if the instance is updated successfully
	assert.Regexp(t, dashboardUrlRegex, inst.DashboardURL)
	// check if the API response is correct
	assert.Regexp(t, dashboardUrlRegex, response.DashboardURL)
}

func TestUpdateExpiredInstance(t *testing.T) {
	instance := internal.Instance{
		InstanceID:      instanceID,
		ServicePlanID:   broker.TrialPlanID,
		GlobalAccountID: "globalaccount_id_init",
		Parameters: internal.ProvisioningParameters{
			PlanID:     broker.TrialPlanID,
			ErsContext: internal.ERSContext{},
		},
	}
	expireTime := instance.CreatedAt.Add(time.Hour * 24 * 14)
	instance.ExpiredAt = &expireTime

	storage := storage.NewMemoryStorage()
	createFakeCRs(t)
	err := storage.Instances().Insert(instance)
	require.NoError(t, err)

	err = storage.Operations().InsertOperation(fixProvisioningOperation("01"))
	require.NoError(t, err)

	kcBuilder := &kcMock.KcBuilder{}

	handler := &handler{}

	queue := &automock.Queue{}
	queue.On("Add", mock.AnythingOfType("string"))
	svc := broker.NewUpdate(broker.Config{}, storage, handler, true, false, true, queue, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	t.Run("should accept if it is same as previous", func(t *testing.T) {
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       broker.KymaServiceID,
			PlanID:          broker.TrialPlanID,
			RawParameters:   nil,
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_init\"}"),
			MaintenanceInfo: nil,
		}, true)
		require.NoError(t, err)
	})

	t.Run("should accept change GA", func(t *testing.T) {
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       broker.KymaServiceID,
			PlanID:          broker.TrialPlanID,
			RawParameters:   nil,
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_new\"}"),
			MaintenanceInfo: nil,
		}, true)
		require.NoError(t, err)
	})

	t.Run("should accept change GA, with params", func(t *testing.T) {
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       broker.KymaServiceID,
			PlanID:          broker.TrialPlanID,
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_new_2\", \"active\":true}"),
			RawParameters:   json.RawMessage(`{"autoScalerMin": 4, "autoScalerMax": 3}`),
			MaintenanceInfo: nil,
		}, true)
		require.NoError(t, err)
	})

	t.Run("should fail as not global account passed", func(t *testing.T) {
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       broker.KymaServiceID,
			PlanID:          broker.TrialPlanID,
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"x\":\"y\", \"active\":true}"),
			RawParameters:   json.RawMessage(`{"autoScalerMin": 4, "autoScalerMax": 3}`),
			MaintenanceInfo: nil,
		}, true)
		require.Error(t, err)
	})
}

func TestSubaccountMovement(t *testing.T) {
	registerCRD()
	runtimeId := createFakeCRs(t)
	defer cleanFakeCRs(t, runtimeId)

	instance := internal.Instance{
		InstanceID:      instanceID,
		RuntimeID:       runtimeId,
		ServicePlanID:   broker.TrialPlanID,
		GlobalAccountID: "InitialGlobalAccountID",
		Parameters: internal.ProvisioningParameters{
			PlanID: broker.TrialPlanID,
			ErsContext: internal.ERSContext{
				GlobalAccountID: "InitialGlobalAccountID",
			},
		},
	}

	storage := storage.NewMemoryStorage()
	err := storage.Instances().Insert(instance)
	require.NoError(t, err)

	err = storage.Operations().InsertOperation(fixProvisioningOperation("01"))
	require.NoError(t, err)

	kcBuilder := &kcMock.KcBuilder{}
	kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.com", nil)

	handler := &handler{}

	queue := &automock.Queue{}
	queue.On("Add", mock.AnythingOfType("string"))

	svc := broker.NewUpdate(broker.Config{SubaccountMovementEnabled: true}, storage, handler, true, true, true, queue, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	t.Run("no move performed so subscription should be empty", func(t *testing.T) {
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       broker.KymaServiceID,
			PlanID:          broker.TrialPlanID,
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"ChangedlGlobalAccountID\"}"),
			RawParameters:   json.RawMessage("{\"name\":\"test\"}"),
			MaintenanceInfo: nil,
		}, true)
		require.NoError(t, err)
		instance, err := storage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, "InitialGlobalAccountID", instance.SubscriptionGlobalAccountID)
		assert.Equal(t, "ChangedlGlobalAccountID", instance.GlobalAccountID)
	})

	t.Run("move subaccount first time", func(t *testing.T) {
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       broker.KymaServiceID,
			PlanID:          broker.TrialPlanID,
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"newGlobalAccountID-v1\"}"),
			MaintenanceInfo: nil,
		}, true)
		require.NoError(t, err)
		instance, err := storage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, "InitialGlobalAccountID", instance.SubscriptionGlobalAccountID)
		assert.Equal(t, "newGlobalAccountID-v1", instance.GlobalAccountID)
	})

	t.Run("move subaccount second time", func(t *testing.T) {
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       broker.KymaServiceID,
			PlanID:          broker.TrialPlanID,
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"newGlobalAccountID-v2\"}"),
			MaintenanceInfo: nil,
		}, true)
		require.NoError(t, err)
		instance, err := storage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, "InitialGlobalAccountID", instance.SubscriptionGlobalAccountID)
		assert.Equal(t, "newGlobalAccountID-v2", instance.GlobalAccountID)
	})
}

func TestLabelChangeWhenMovingSubaccount(t *testing.T) {
	const (
		oldGlobalAccountId = "first-global-account-id"
		newGlobalAccountId = "changed-global-account-id"
	)
	registerCRD()
	createCRDs(t)
	runtimeId := createFakeCRs(t)
	defer cleanFakeCRs(t, runtimeId)

	instance := internal.Instance{
		InstanceID:      instanceID,
		ServicePlanID:   broker.TrialPlanID,
		GlobalAccountID: oldGlobalAccountId,
		RuntimeID:       runtimeId,
		Parameters: internal.ProvisioningParameters{
			PlanID: broker.TrialPlanID,
			ErsContext: internal.ERSContext{
				GlobalAccountID: newGlobalAccountId,
			},
		},
	}

	storage := storage.NewMemoryStorage()
	err := storage.Instances().Insert(instance)
	require.NoError(t, err)

	err = storage.Operations().InsertOperation(fixProvisioningOperation("01"))
	require.NoError(t, err)

	kcBuilder := &kcMock.KcBuilder{}
	kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.com.dummy", nil)

	handler := &handler{}

	queue := &automock.Queue{}
	queue.On("Add", mock.AnythingOfType("string"))

	svc := broker.NewUpdate(broker.Config{SubaccountMovementEnabled: true}, storage, handler, true, true, true, queue, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	t.Run("simulate flow of moving account with labels on CRs", func(t *testing.T) {
		// initial state of instance - moving account was never donex
		i, e := storage.Instances().GetByID(instanceID)
		require.NoError(t, e)
		assert.Equal(t, oldGlobalAccountId, i.GlobalAccountID)
		assert.Empty(t, i.SubscriptionGlobalAccountID)
		assert.Equal(t, runtimeId, i.RuntimeID)

		// simulate moving account with new global account id - it means that we should update labels in CR
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       broker.KymaServiceID,
			PlanID:          broker.TrialPlanID,
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"changed-global-account-id\"}"),
			MaintenanceInfo: nil,
		}, true)
		require.NoError(t, err)

		// after update instance should have new global account id and old global account id as subscription global account id, subsciprion global id is set only once.
		i, err = storage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, newGlobalAccountId, i.GlobalAccountID)
		assert.Equal(t, oldGlobalAccountId, i.SubscriptionGlobalAccountID)
		assert.Equal(t, runtimeId, i.RuntimeID)

		// all CRs should have new global account id as label
		gvk, err := customresources.GvkByName(customresources.KymaCr)
		require.NoError(t, err)
		cr := &unstructured.Unstructured{}
		cr.SetGroupVersionKind(gvk)
		err = fakeKcpK8sClient.Get(context.Background(), client.ObjectKey{Name: i.RuntimeID, Namespace: broker.KcpNamespace}, cr)
		require.NoError(t, err)
		labels := cr.GetLabels()
		assert.Len(t, labels, 1)
		assert.Equal(t, newGlobalAccountId, labels[customresources.GlobalAccountIdLabel])

		gvk, err = customresources.GvkByName(customresources.RuntimeCr)
		require.NoError(t, err)
		cr = &unstructured.Unstructured{}
		cr.SetGroupVersionKind(gvk)
		err = fakeKcpK8sClient.Get(context.Background(), client.ObjectKey{Name: i.RuntimeID, Namespace: broker.KcpNamespace}, cr)
		require.NoError(t, err)
		labels = cr.GetLabels()
		assert.Len(t, labels, 1)
		assert.Equal(t, newGlobalAccountId, labels[customresources.GlobalAccountIdLabel])

		gvk, err = customresources.GvkByName(customresources.GardenerClusterCr)
		require.NoError(t, err)
		cr = &unstructured.Unstructured{}
		cr.SetGroupVersionKind(gvk)
		err = fakeKcpK8sClient.Get(context.Background(), client.ObjectKey{Name: i.RuntimeID, Namespace: broker.KcpNamespace}, cr)
		require.NoError(t, err)
		labels = cr.GetLabels()
		assert.Len(t, labels, 1)
		assert.Equal(t, newGlobalAccountId, labels[customresources.GlobalAccountIdLabel])
	})
}

func TestUpdateUnsupportedMachine(t *testing.T) {
	// given
	instance := fixture.FixInstance(instanceID)
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	provisioning := fixProvisioningOperation("provisioning01")
	provisioning.ProviderValues = &internal.ProviderValues{
		ProviderType: "azure",
	}
	err = st.Operations().InsertOperation(provisioning)
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))

	kcBuilder := &kcMock.KcBuilder{}
	svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	// when
	_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:       "",
		PlanID:          broker.AzurePlanID,
		RawParameters:   json.RawMessage("{\"machineType\":" + "\"Standard_D16s_v5\"" + "}"),
		PreviousValues:  domain.PreviousValues{},
		RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
		MaintenanceInfo: nil,
	}, true)

	// then
	assert.EqualError(t, err, "In the region westeurope, the machine type Standard_D16s_v5 is not available, it is supported in the brazilsouth, uksouth")
}

func TestUpdateUnsupportedMachineInAdditionalWorkerNodePools(t *testing.T) {
	// given
	instance := fixture.FixInstance(instanceID)
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	provisioning := fixProvisioningOperation("provisioning01")
	provisioning.ProviderValues = &internal.ProviderValues{
		ProviderType: "azure",
	}
	err = st.Operations().InsertOperation(provisioning)
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))

	kcBuilder := &kcMock.KcBuilder{}
	svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	testCases := []struct {
		name                      string
		additionalWorkerNodePools string
		expectedError             string
	}{
		{
			name:                      "Single unsupported machine type",
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "Standard_D8s_v5", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             "In the region westeurope, the following machine types are not available: Standard_D8s_v5 (used in: name-1), supported in the brazilsouth, uksouth",
		},
		{
			name:                      "Multiple unsupported machine types",
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "Standard_D8s_v5", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}, {"name": "name-2", "machineType": "Standard_D16s_v5", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             "In the region westeurope, the following machine types are not available: Standard_D8s_v5 (used in: name-1), supported in the brazilsouth, uksouth; Standard_D16s_v5 (used in: name-2), supported in the brazilsouth, uksouth",
		},
		{
			name:                      "Duplicate unsupported machine type",
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "Standard_D8s_v5", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}, {"name": "name-2", "machineType": "Standard_D8s_v5", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             "In the region westeurope, the following machine types are not available: Standard_D8s_v5 (used in: name-1, name-2), supported in the brazilsouth, uksouth",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// when
			_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
				ServiceID:       "",
				PlanID:          broker.AzurePlanID,
				RawParameters:   json.RawMessage("{\"additionalWorkerNodePools\":" + tc.additionalWorkerNodePools + "}"),
				PreviousValues:  domain.PreviousValues{},
				RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
				MaintenanceInfo: nil,
			}, true)

			// then
			assert.EqualError(t, err, tc.expectedError)
		})
	}
}

func TestUpdateInternalOnlyMainMachineTypeForInternalUser(t *testing.T) {
	// given
	instance := fixture.FixInstance(instanceID)
	instance.ServicePlanID = broker.AWSPlanID
	instance.Parameters.Parameters.Region = ptr.String("eu-central-1")
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)

	op := fixProvisioningOperation("provisioning01")
	op.ProvisioningParameters.Parameters.Region = ptr.String("eu-central-1")
	err = st.Operations().InsertOperation(op)
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}
	kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.dummy", nil)

	svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	// when
	_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:       "",
		PlanID:          broker.AWSPlanID,
		RawParameters:   json.RawMessage(`{"machineType":"m5.16xlarge"}`),
		PreviousValues:  domain.PreviousValues{},
		RawContext:      json.RawMessage(`{"globalaccount_id":"globalaccount_id_1", "active":true}`),
		MaintenanceInfo: nil,
	}, true)

	// then
	assert.NoError(t, err)
}

func TestUpdateInternalOnlyMainMachineTypeForExternalCustomer(t *testing.T) {
	// given
	instance := fixture.FixInstance(instanceID)
	instance.ServicePlanID = broker.AWSPlanID
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)

	provisioning := fixProvisioningOperation("provisioning01")
	provisioning.ProviderValues.ProviderType = "aws"
	err = st.Operations().InsertOperation(provisioning)
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}

	svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	// when
	_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:       "",
		PlanID:          broker.AWSPlanID,
		RawParameters:   json.RawMessage(fmt.Sprintf(`{"machineType":"%s"}`, "m5.16xlarge")),
		PreviousValues:  domain.PreviousValues{},
		RawContext:      json.RawMessage(`{"globalaccount_id":"globalaccount_id_1", "active":true, "license_type": "CUSTOMER"}`),
		MaintenanceInfo: nil,
	}, true)

	// then
	assert.EqualError(t, err, "Machine type m5.16xlarge is not available for your account. For details, please contact your sales representative.")
}

func TestUpdateInternalOnlyMachineForInternalUser(t *testing.T) {
	// given
	instance := fixture.FixInstance(instanceID)
	instance.Parameters.Parameters.Region = ptr.String("uksouth")
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)

	op := fixProvisioningOperation("provisioning01")
	op.ProvisioningParameters.Parameters.Region = ptr.String("uksouth")
	err = st.Operations().InsertOperation(op)
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}
	kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.dummy", nil)

	svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	additionalWorkerNodePools := `[{"name": "name-1", "machineType": "Standard_NC4as_T4_v3", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`
	// when
	_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:       "",
		PlanID:          broker.AzurePlanID,
		RawParameters:   json.RawMessage("{\"machineType\":\"Standard_D16s_v5\", \"additionalWorkerNodePools\": " + additionalWorkerNodePools + "}"),
		PreviousValues:  domain.PreviousValues{},
		RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
		MaintenanceInfo: nil,
	}, true)

	// then
	assert.NoError(t, err)
}

func TestUpdateInternalOnlyMachinesForExternalCustomer(t *testing.T) {
	for tn, tc := range map[string]struct {
		planID                    string
		additionalWorkerNodePools string
		expectedError             string
	}{
		"single AWS internal-only machine (prefix g6)": {
			planID:                    broker.AWSPlanID,
			additionalWorkerNodePools: additionalWorkerNodePools,
			expectedError:             "The following machine types: g6.xlarge (used in worker node pools: name-1) are not available for your account. For details, please contact your sales representative.",
		},
		"multiple AWS internal-only machines (prefix g6)": {
			planID:                    broker.AWSPlanID,
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "g6.xlarge", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}, {"name": "name-2", "machineType": "g6.2xlarge", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             "The following machine types: g6.xlarge (used in worker node pools: name-1), g6.2xlarge (used in worker node pools: name-2) are not available for your account. For details, please contact your sales representative.",
		},
		"duplicate AWS internal-only machine (prefix g6)": {
			planID:                    broker.AWSPlanID,
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "g6.xlarge", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}, {"name": "name-2", "machineType": "g6.xlarge", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             "The following machine types: g6.xlarge (used in worker node pools: name-1, name-2) are not available for your account. For details, please contact your sales representative.",
		},
		"single AWS internal-only machine (prefix g4dn)": {
			planID:                    broker.AWSPlanID,
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "g4dn.xlarge", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             "The following machine types: g4dn.xlarge (used in worker node pools: name-1) are not available for your account. For details, please contact your sales representative.",
		},
		"single GCP internal-only machine (prefix g2-standard)": {
			planID:                    broker.GCPPlanID,
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "g2-standard-4", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             "The following machine types: g2-standard-4 (used in worker node pools: name-1) are not available for your account. For details, please contact your sales representative.",
		},
		"single Azure internal-only machine (prefix Standard_NC)": {
			planID:                    broker.AzurePlanID,
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "Standard_NC4as_T4_v3", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             "The following machine types: Standard_NC4as_T4_v3 (used in worker node pools: name-1) are not available for your account. For details, please contact your sales representative.",
		},
	} {
		t.Run(tn, func(t *testing.T) {
			// given
			instance := fixture.FixInstance(instanceID)
			instance.ServicePlanID = tc.planID
			st := storage.NewMemoryStorage()
			err := st.Instances().Insert(instance)
			require.NoError(t, err)
			provisioning := fixProvisioningOperation("provisioning01")
			switch tc.planID {
			case broker.AWSPlanID:
				provisioning.ProviderValues.ProviderType = "aws"
			case broker.GCPPlanID:
				provisioning.ProviderValues.ProviderType = "gcp"
			case broker.AzurePlanID:
				provisioning.ProviderValues.ProviderType = "azure"
			}
			err = st.Operations().InsertOperation(provisioning)
			require.NoError(t, err)

			handler := &handler{}
			q := &automock.Queue{}
			q.On("Add", mock.AnythingOfType("string"))
			kcBuilder := &kcMock.KcBuilder{}

			svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
				fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

			// when
			_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
				ServiceID:       "",
				PlanID:          tc.planID,
				RawParameters:   json.RawMessage("{\"additionalWorkerNodePools\":" + tc.additionalWorkerNodePools + "}"),
				PreviousValues:  domain.PreviousValues{},
				RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true, \"license_type\": \"CUSTOMER\"}"),
				MaintenanceInfo: nil,
			}, true)

			// then
			assert.EqualError(t, err, tc.expectedError)
		})
	}
}

func TestUpdateAutoScalerConfigurationInAdditionalWorkerNodePools(t *testing.T) {
	// given
	instance := fixture.FixInstance(instanceID)
	instance.ServicePlanID = broker.AWSPlanID
	instance.Parameters.PlanID = broker.AWSPlanID
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	provisioning := fixProvisioningOperation("provisioning01")
	provisioning.ProvisioningParameters.PlanID = broker.AWSPlanID
	err = st.Operations().InsertOperation(provisioning)
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))

	kcBuilder := &kcMock.KcBuilder{}
	svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	testCases := []struct {
		name                      string
		additionalWorkerNodePools string
		expectedError             string
	}{
		{
			name:                      "Single auto scaler configuration error",
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 20, "autoScalerMax": 3}]`,
			expectedError:             "The following additionalWorkerPools have validation issues: AutoScalerMax value 3 should be larger than AutoScalerMin value 20 for name-1 additional worker node pool.",
		},
		{
			name:                      "Multiple auto scaler configuration errors",
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 20, "autoScalerMax": 3}, {"name": "name-2", "machineType": "m6i.large", "haZones": true, "autoScalerMin": 1, "autoScalerMax": 20}]`,
			expectedError:             "The following additionalWorkerPools have validation issues: AutoScalerMax value 3 should be larger than AutoScalerMin value 20 for name-1 additional worker node pool; AutoScalerMin value 1 should be at least 3 when HA zones are enabled for name-2 additional worker node pool.",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// when
			_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
				ServiceID:       "",
				PlanID:          broker.AWSPlanID,
				RawParameters:   json.RawMessage("{\"additionalWorkerNodePools\":" + tc.additionalWorkerNodePools + "}"),
				PreviousValues:  domain.PreviousValues{},
				RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
				MaintenanceInfo: nil,
			}, true)

			// then
			assert.EqualError(t, err, tc.expectedError)
		})
	}
}

func TestAvailableZonesValidationDuringUpdate(t *testing.T) {
	// given
	instance := fixture.FixInstance(instanceID)
	instance.ServicePlanID = broker.AWSPlanID
	instance.Parameters.PlanID = broker.AWSPlanID
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	provisioning := fixProvisioningOperation("provisioning01")
	provisioning.ProvisioningParameters.PlanID = broker.AWSPlanID
	provisioning.ProvisioningParameters.Parameters.Region = ptr.String("westeurope")
	err = st.Operations().InsertOperation(provisioning)
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}

	imConfig := broker.InfrastructureManager{
		UseSmallerMachineTypes: false,
	}

	svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfig, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	// when
	_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:       "",
		PlanID:          broker.AWSPlanID,
		RawParameters:   json.RawMessage("{\"additionalWorkerNodePools\":" + additionalWorkerNodePools + "}"),
		PreviousValues:  domain.PreviousValues{},
		RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
		MaintenanceInfo: nil,
	}, true)

	// then
	assert.EqualError(t, err, "In the westeurope, the machine types: g6.xlarge (used in worker node pools: name-1) are not available in 3 zones. If you want to use this machine types, set HA to false.")
}

func TestMachineTypeUpdateInMultipleAdditionalWorkerNodePools(t *testing.T) {

	// the test tries to update 2 of 4 additional worker node pools with different machine types and creates another one

	// given
	instance := fixture.FixInstance(instanceID)
	instance.Parameters.Parameters.AdditionalWorkerNodePools = []pkg.AdditionalWorkerNodePool{
		{
			Name:          "name-1",
			MachineType:   "Standard_D2s_v5",
			HAZones:       true,
			AutoScalerMin: 3,
			AutoScalerMax: 20,
		},
		{
			Name:          "name-2",
			MachineType:   "Standard_NC8as_T4_v3",
			HAZones:       true,
			AutoScalerMin: 3,
			AutoScalerMax: 20,
		},
		{
			Name:          "name-3",
			MachineType:   "Standard_D2s_v5",
			HAZones:       true,
			AutoScalerMin: 3,
			AutoScalerMax: 20,
		},
		{
			Name:          "name-4",
			MachineType:   "Standard_NC8as_T4_v3",
			HAZones:       true,
			AutoScalerMin: 3,
			AutoScalerMax: 20,
		},
	}
	instance.Parameters.Parameters.Region = ptr.String("brazilsouth")
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	op := fixProvisioningOperation("provisioning01")
	op.ProvisioningParameters.Parameters.Region = ptr.String("brazilsouth")
	err = st.Operations().InsertOperation(op)
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))

	imConfig := broker.InfrastructureManager{
		UseSmallerMachineTypes: false,
	}

	kcBuilder := &kcMock.KcBuilder{}
	kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.dummy", nil)
	svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfig, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	additionalWorkerNodePools := `[
{"name": "name-1", "machineType": "Standard_NC8as_T4_v3", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20},
{"name": "name-2", "machineType": "Standard_D2s_v5", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20},
{"name": "name-new", "machineType": "Standard_D2s_v5", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}
]`
	// when
	_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:       "",
		PlanID:          broker.AzurePlanID,
		RawParameters:   json.RawMessage("{\"machineType\":\"Standard_D16s_v5\", \"additionalWorkerNodePools\": " + additionalWorkerNodePools + "}"),
		PreviousValues:  domain.PreviousValues{},
		RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
		MaintenanceInfo: nil,
	}, true)

	assert.Equal(t, "The following additionalWorkerPools have validation issues: You cannot update the machine type in the name-1 additional worker node pool to Standard_NC8as_T4_v3. You cannot perform updates to compute-intensive machine types; You cannot update the Standard_NC8as_T4_v3 machine type in the name-2 additional worker node pool. You cannot perform updates from compute-intensive machine types. You can update your virtual machine type only within the general-purpose machine types.", err.Error())
}

func TestMachineTypeUpdateInAdditionalWorkerNodePools_FromAdditionalMachineToAdditionalMachine(t *testing.T) {
	for tn, tc := range map[string]struct {
		InitialMachineType string
		UpdatedMachineType string
		ExpectedError      string
	}{
		"Standard_NC4as_T4_v3 to Standard_NC8as_T4_v3": {
			InitialMachineType: "Standard_NC4as_T4_v3",
			UpdatedMachineType: "Standard_NC8as_T4_v3",
			ExpectedError:      "You cannot update the Standard_NC4as_T4_v3 machine type in the name-1 additional worker node pool. You cannot perform updates from compute-intensive machine types. You can update your virtual machine type only within the general-purpose machine types.",
		},
		"Standard_D2s_v5 to Standard_D4s_v5": {
			InitialMachineType: "Standard_D2s_v5",
			UpdatedMachineType: "Standard_D4s_v5",
			ExpectedError:      "",
		},
		"Standard_D2s_v5 to Standard_NC8as_T4_v3": {
			InitialMachineType: "Standard_D2s_v5",
			UpdatedMachineType: "Standard_NC8as_T4_v3",
			ExpectedError:      "You cannot update the machine type in the name-1 additional worker node pool to Standard_NC8as_T4_v3. You cannot perform updates to compute-intensive machine types. You can update your virtual machine type only within the general-purpose machine types.",
		},
		"Standard_NC4as_T4_v3 to Standard_D2s_v5": {
			InitialMachineType: "Standard_NC4as_T4_v3",
			UpdatedMachineType: "Standard_D2s_v5",
			ExpectedError:      "You cannot update the Standard_NC4as_T4_v3 machine type in the name-1 additional worker node pool. You cannot perform updates from compute-intensive machine types. You can update your virtual machine type only within the general-purpose machine types.",
		},
	} {
		t.Run(tn, func(t *testing.T) {

			// given
			instance := fixture.FixInstance(instanceID)
			instance.Parameters.Parameters.AdditionalWorkerNodePools = []pkg.AdditionalWorkerNodePool{
				{
					Name:          "name-1",
					MachineType:   tc.InitialMachineType,
					HAZones:       true,
					AutoScalerMin: 3,
					AutoScalerMax: 20,
				},
			}
			instance.Parameters.Parameters.Region = ptr.String("brazilsouth")
			st := storage.NewMemoryStorage()
			err := st.Instances().Insert(instance)
			require.NoError(t, err)
			op := fixProvisioningOperation("provisioning01")
			op.ProvisioningParameters.Parameters.Region = ptr.String("brazilsouth")
			err = st.Operations().InsertOperation(op)
			require.NoError(t, err)

			handler := &handler{}
			q := &automock.Queue{}
			q.On("Add", mock.AnythingOfType("string"))

			imConfig := broker.InfrastructureManager{
				UseSmallerMachineTypes: false,
			}

			kcBuilder := &kcMock.KcBuilder{}
			kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.dummy", nil)
			svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
				fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfig, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

			additionalWorkerNodePools := fmt.Sprintf(`[{"name": "name-1", "machineType": "%s", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`, tc.UpdatedMachineType)
			// when
			_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
				ServiceID:       "",
				PlanID:          broker.AzurePlanID,
				RawParameters:   json.RawMessage("{\"machineType\":\"Standard_D16s_v5\", \"additionalWorkerNodePools\": " + additionalWorkerNodePools + "}"),
				PreviousValues:  domain.PreviousValues{},
				RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
				MaintenanceInfo: nil,
			}, true)

			// then
			if tc.ExpectedError == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tc.ExpectedError)
			}
		})
	}
}

func TestUpdateAdditionalProperties(t *testing.T) {
	t.Run("file should contain request with additional properties", func(t *testing.T) {
		// given
		tempDir := t.TempDir()
		expectedFile := filepath.Join(tempDir, additionalproperties.UpdateRequestsFileName)
		instance := fixture.FixInstance(instanceID)
		instance.Parameters.Parameters.Region = ptr.String("uksouth")
		st := storage.NewMemoryStorage()
		err := st.Instances().Insert(instance)
		require.NoError(t, err)
		op := fixProvisioningOperation("provisioning01")
		op.ProvisioningParameters.Parameters.Region = ptr.String("uksouth")
		err = st.Operations().InsertOperation(op)
		require.NoError(t, err)

		handler := &handler{}
		q := &automock.Queue{}
		q.On("Add", mock.AnythingOfType("string"))

		kcBuilder := &kcMock.KcBuilder{}
		kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.dummy", nil)
		svc := broker.NewUpdate(broker.Config{MonitorAdditionalProperties: true, AdditionalPropertiesPath: tempDir}, st, handler, true, true, false, q, broker.PlansConfig{},
			fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

		// when
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AzurePlanID,
			RawParameters:   json.RawMessage("{\"machineType\":\"Standard_D16s_v5\",\"test\":\"test\"}"),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"subaccount_id\":\"subaccount_id_1\", \"active\":true}"),
			MaintenanceInfo: nil,
		}, true)

		// then
		assert.NoError(t, err)

		contents, err := os.ReadFile(expectedFile)
		assert.NoError(t, err)

		lines := bytes.Split(contents, []byte("\n"))
		assert.Greater(t, len(lines), 0)
		var entry map[string]interface{}
		err = json.Unmarshal(lines[0], &entry)
		assert.NoError(t, err)

		assert.Equal(t, "globalaccount_id_1", entry["globalAccountID"])
		assert.Equal(t, "subaccount_id_1", entry["subAccountID"])
		assert.Equal(t, instanceID, entry["instanceID"])
	})

	t.Run("file should contain two requests with additional properties", func(t *testing.T) {
		// given
		tempDir := t.TempDir()
		expectedFile := filepath.Join(tempDir, additionalproperties.UpdateRequestsFileName)
		instance := fixture.FixInstance(instanceID)
		instance.Parameters.Parameters.Region = ptr.String("uksouth")
		st := storage.NewMemoryStorage()
		err := st.Instances().Insert(instance)
		require.NoError(t, err)
		op := fixProvisioningOperation("provisioning01")
		op.ProvisioningParameters.Parameters.Region = ptr.String("uksouth")
		err = st.Operations().InsertOperation(op)
		require.NoError(t, err)

		handler := &handler{}
		q := &automock.Queue{}
		q.On("Add", mock.AnythingOfType("string"))

		kcBuilder := &kcMock.KcBuilder{}
		kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.dummy", nil)
		svc := broker.NewUpdate(broker.Config{MonitorAdditionalProperties: true, AdditionalPropertiesPath: tempDir}, st, handler, true, true, false, q, broker.PlansConfig{},
			fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

		// when
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AzurePlanID,
			RawParameters:   json.RawMessage("{\"machineType\":\"Standard_D16s_v5\",\"test\":\"test\"}"),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"subaccount_id\":\"subaccount_id_1\", \"active\":true}"),
			MaintenanceInfo: nil,
		}, true)
		assert.NoError(t, err)

		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AzurePlanID,
			RawParameters:   json.RawMessage("{\"machineType\":\"Standard_D16s_v5\",\"test\":\"test\"}"),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"subaccount_id\":\"subaccount_id_1\", \"active\":true}"),
			MaintenanceInfo: nil,
		}, true)
		assert.NoError(t, err)

		// then
		contents, err := os.ReadFile(expectedFile)
		assert.NoError(t, err)
		lines := bytes.Split(contents, []byte("\n"))
		assert.Equal(t, len(lines), 3)
		var entry map[string]interface{}

		err = json.Unmarshal(lines[0], &entry)
		assert.NoError(t, err)
		assert.Equal(t, "globalaccount_id_1", entry["globalAccountID"])
		assert.Equal(t, "subaccount_id_1", entry["subAccountID"])
		assert.Equal(t, instanceID, entry["instanceID"])

		err = json.Unmarshal(lines[1], &entry)
		assert.NoError(t, err)
		assert.Equal(t, "globalaccount_id_1", entry["globalAccountID"])
		assert.Equal(t, "subaccount_id_1", entry["subAccountID"])
		assert.Equal(t, instanceID, entry["instanceID"])
	})

	t.Run("file should not contain request without additional properties", func(t *testing.T) {
		// given
		tempDir := t.TempDir()
		expectedFile := filepath.Join(tempDir, additionalproperties.UpdateRequestsFileName)
		instance := fixture.FixInstance(instanceID)
		instance.Parameters.Parameters.Region = ptr.String("uksouth")
		st := storage.NewMemoryStorage()
		err := st.Instances().Insert(instance)
		require.NoError(t, err)
		op := fixProvisioningOperation("provisioning01")
		op.ProvisioningParameters.Parameters.Region = ptr.String("uksouth")
		err = st.Operations().InsertOperation(op)
		require.NoError(t, err)

		handler := &handler{}
		q := &automock.Queue{}
		q.On("Add", mock.AnythingOfType("string"))

		kcBuilder := &kcMock.KcBuilder{}
		kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.dummy", nil)
		svc := broker.NewUpdate(broker.Config{MonitorAdditionalProperties: true, AdditionalPropertiesPath: tempDir}, st, handler, true, true, false, q, broker.PlansConfig{},
			fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

		// when
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:       "",
			PlanID:          broker.AzurePlanID,
			RawParameters:   json.RawMessage("{\"machineType\":\"Standard_D16s_v5\"}"),
			PreviousValues:  domain.PreviousValues{},
			RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"subaccount_id\":\"subaccount_id_1\", \"active\":true}"),
			MaintenanceInfo: nil,
		}, true)

		// then
		assert.NoError(t, err)

		contents, err := os.ReadFile(expectedFile)
		assert.Nil(t, contents)
		assert.Error(t, err)
	})
}

func TestQuotaLimitCheckDuringUpdate(t *testing.T) {
	// given
	instance := internal.Instance{
		InstanceID:    instanceID,
		ServicePlanID: broker.AWSPlanID,
		Parameters: internal.ProvisioningParameters{
			PlanID: broker.AWSPlanID,
			ErsContext: internal.ERSContext{
				TenantID:        "",
				SubAccountID:    "",
				GlobalAccountID: "",
			},
		},
	}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}

	t.Run("should create new operation if there is no other instances", func(t *testing.T) {
		st := storage.NewMemoryStorage()
		err := st.Instances().Insert(instance)
		require.NoError(t, err)
		provisioningOperation := fixProvisioningOperation("01")
		provisioningOperation.ProvisioningParameters.PlanID = broker.AWSPlanID
		err = st.Operations().InsertOperation(provisioningOperation)
		require.NoError(t, err)
		quotaClient := &automock.QuotaClient{}
		quotaClient.On("GetQuota", subAccountID, broker.BuildRuntimeAWSPlanName).Return(1, nil)
		svc := broker.NewUpdate(broker.Config{
			EnablePlanUpgrades: true,
			CheckQuotaLimit:    true,
		}, st, &handler{}, true, false, true, q, broker.PlansConfig{},
			fixValueProvider(t), fixLogger(),
			dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), quotaClient, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

		// when
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:      "",
			PlanID:         broker.BuildRuntimeAWSPlanID,
			RawParameters:  json.RawMessage("{}"),
			PreviousValues: domain.PreviousValues{},
			RawContext:     json.RawMessage(fmt.Sprintf(`{"subaccount_id": "%s"}`, subAccountID)),
		}, true)

		// then
		assert.NoError(t, err)
	})

	t.Run("should fail if there is no unassigned quota", func(t *testing.T) {
		st := storage.NewMemoryStorage()
		err := st.Instances().Insert(instance)
		require.NoError(t, err)
		provisioningOperation := fixProvisioningOperation("01")
		provisioningOperation.ProvisioningParameters.PlanID = broker.AWSPlanID
		err = st.Operations().InsertOperation(provisioningOperation)
		require.NoError(t, err)
		err = st.Instances().Insert(internal.Instance{
			InstanceID:    otherInstanceID,
			SubAccountID:  subAccountID,
			ServicePlanID: broker.BuildRuntimeAWSPlanID,
			Parameters: internal.ProvisioningParameters{
				PlanID: broker.BuildRuntimeAWSPlanID,
				ErsContext: internal.ERSContext{
					SubAccountID: subAccountID,
				},
			},
		})
		require.NoError(t, err)
		quotaClient := &automock.QuotaClient{}
		quotaClient.On("GetQuota", subAccountID, broker.BuildRuntimeAWSPlanName).Return(1, nil)
		svc := broker.NewUpdate(broker.Config{
			EnablePlanUpgrades: true,
			CheckQuotaLimit:    true,
		}, st, &handler{}, true, false, true, q, broker.PlansConfig{},
			fixValueProvider(t), fixLogger(),
			dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), quotaClient, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

		// when
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:      "",
			PlanID:         broker.BuildRuntimeAWSPlanID,
			RawParameters:  json.RawMessage("{}"),
			PreviousValues: domain.PreviousValues{},
			RawContext:     json.RawMessage(fmt.Sprintf(`{"subaccount_id": "%s"}`, subAccountID)),
		}, true)

		// then
		assert.EqualError(t, err, "Kyma instances quota exceeded for plan build-runtime-aws. assignedQuota: 1, remainingQuota: 0. Contact your administrator.")
	})

	t.Run("should create new operation if there is unassigned quota", func(t *testing.T) {
		st := storage.NewMemoryStorage()
		err := st.Instances().Insert(instance)
		require.NoError(t, err)
		provisioningOperation := fixProvisioningOperation("01")
		provisioningOperation.ProvisioningParameters.PlanID = broker.AWSPlanID
		err = st.Operations().InsertOperation(provisioningOperation)
		require.NoError(t, err)
		err = st.Instances().Insert(internal.Instance{
			InstanceID:    otherInstanceID,
			SubAccountID:  subAccountID,
			ServicePlanID: broker.BuildRuntimeAWSPlanID,
			Parameters: internal.ProvisioningParameters{
				PlanID: broker.BuildRuntimeAWSPlanID,
				ErsContext: internal.ERSContext{
					SubAccountID: subAccountID,
				},
			},
		})
		require.NoError(t, err)
		quotaClient := &automock.QuotaClient{}
		quotaClient.On("GetQuota", subAccountID, broker.BuildRuntimeAWSPlanName).Return(2, nil)
		svc := broker.NewUpdate(broker.Config{
			EnablePlanUpgrades: true,
			CheckQuotaLimit:    true,
		}, st, &handler{}, true, false, true, q, broker.PlansConfig{},
			fixValueProvider(t), fixLogger(),
			dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), quotaClient, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

		// when
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:      "",
			PlanID:         broker.BuildRuntimeAWSPlanID,
			RawParameters:  json.RawMessage("{}"),
			PreviousValues: domain.PreviousValues{},
			RawContext:     json.RawMessage(fmt.Sprintf(`{"subaccount_id": "%s"}`, subAccountID)),
		}, true)

		// then
		assert.NoError(t, err)
	})

	t.Run("should fail if quota client returns error", func(t *testing.T) {
		st := storage.NewMemoryStorage()
		err := st.Instances().Insert(instance)
		require.NoError(t, err)
		provisioningOperation := fixProvisioningOperation("01")
		provisioningOperation.ProvisioningParameters.PlanID = broker.AWSPlanID
		err = st.Operations().InsertOperation(provisioningOperation)
		require.NoError(t, err)
		err = st.Instances().Insert(internal.Instance{
			InstanceID:    otherInstanceID,
			SubAccountID:  subAccountID,
			ServicePlanID: broker.BuildRuntimeAWSPlanID,
			Parameters: internal.ProvisioningParameters{
				PlanID: broker.BuildRuntimeAWSPlanID,
				ErsContext: internal.ERSContext{
					SubAccountID: subAccountID,
				},
			},
		})
		require.NoError(t, err)
		quotaClient := &automock.QuotaClient{}
		quotaClient.On("GetQuota", subAccountID, broker.BuildRuntimeAWSPlanName).Return(0, fmt.Errorf("error message"))
		svc := broker.NewUpdate(broker.Config{
			EnablePlanUpgrades: true,
			CheckQuotaLimit:    true,
		}, st, &handler{}, true, false, true, q, broker.PlansConfig{},
			fixValueProvider(t), fixLogger(),
			dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), quotaClient, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

		// when
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:      "",
			PlanID:         broker.BuildRuntimeAWSPlanID,
			RawParameters:  json.RawMessage("{}"),
			PreviousValues: domain.PreviousValues{},
			RawContext:     json.RawMessage(fmt.Sprintf(`{"subaccount_id": "%s"}`, subAccountID)),
		}, true)

		// then
		assert.EqualError(t, err, "Failed to get assigned quota for plan build-runtime-aws: error message.")
	})

	t.Run("should create new operation if there is no unassigned quota but whitelisted subaccount", func(t *testing.T) {
		st := storage.NewMemoryStorage()
		err := st.Instances().Insert(instance)
		require.NoError(t, err)
		provisioningOperation := fixProvisioningOperation("01")
		provisioningOperation.ProvisioningParameters.PlanID = broker.AWSPlanID
		err = st.Operations().InsertOperation(provisioningOperation)
		require.NoError(t, err)
		err = st.Instances().Insert(internal.Instance{
			InstanceID:    otherInstanceID,
			SubAccountID:  subAccountID,
			ServicePlanID: broker.BuildRuntimeAWSPlanID,
			Parameters: internal.ProvisioningParameters{
				PlanID: broker.BuildRuntimeAWSPlanID,
				ErsContext: internal.ERSContext{
					SubAccountID: subAccountID,
				},
			},
		})
		require.NoError(t, err)
		quotaClient := &automock.QuotaClient{}
		quotaClient.On("GetQuota", subAccountID, broker.BuildRuntimeAWSPlanName).Return(1, nil)
		svc := broker.NewUpdate(broker.Config{
			EnablePlanUpgrades: true,
			CheckQuotaLimit:    true,
		}, st, &handler{}, true, false, true, q, broker.PlansConfig{},
			fixValueProvider(t), fixLogger(),
			dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), quotaClient, whitelist.Set{subAccountID: struct{}{}}, nil, nil, nil, nil, blocklist.OperationBlocklist{})

		// when
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:      "",
			PlanID:         broker.BuildRuntimeAWSPlanID,
			RawParameters:  json.RawMessage("{}"),
			PreviousValues: domain.PreviousValues{},
			RawContext:     json.RawMessage(fmt.Sprintf(`{"subaccount_id": "%s"}`, subAccountID)),
		}, true)

		// then
		assert.NoError(t, err)
	})
}

func TestZonesDiscoveryDuringUpdate(t *testing.T) {
	// given
	instance := fixture.FixInstance(instanceID)
	region := "eu-west-2"
	instance.Parameters.Parameters.Region = &region
	instance.Provider = pkg.AWS
	instance.ServicePlanID = broker.AWSPlanID
	instance.Parameters.PlanID = broker.AWSPlanID
	st := storage.NewMemoryStorage()
	err := st.Instances().Insert(instance)
	require.NoError(t, err)
	provisioning := fixProvisioningOperation("provisioning01")
	err = st.Operations().InsertOperation(provisioning)
	require.NoError(t, err)

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))

	rulesService, err := rules.NewRulesServiceFromSlice([]string{"aws"}, sets.New("aws"), sets.New("aws"))
	require.NoError(t, err)

	kcBuilder := &kcMock.KcBuilder{}

	testCases := []struct {
		name                      string
		zones                     map[string][]string
		awsError                  error
		additionalWorkerNodePools string
		expectedError             string
	}{
		{
			name:                      "Should fail if AWS returns error for Kyma worker node pool",
			awsError:                  fmt.Errorf("AWS error"),
			additionalWorkerNodePools: additionalWorkerNodePools,
			expectedError:             "Failed to validate the number of available zones. Please try again later.",
		},
		{
			name: "Should fail if not enough zones for Kyma worker node pool",
			zones: map[string][]string{
				"m6i.large": {"eu-west-2a", "eu-west-2b"},
			},
			additionalWorkerNodePools: additionalWorkerNodePools,
			expectedError:             "In the eu-west-2, the m6i.large machine type is not available in 3 zones.",
		},
		{
			name: "Should fail if machine type in additional worker node pool is not available",
			zones: map[string][]string{
				"m6i.large": {"eu-west-2a", "eu-west-2b", "eu-west-2c", "eu-west-2d"},
				"g6.xlarge": {},
			},
			additionalWorkerNodePools: additionalWorkerNodePools,
			expectedError:             "In the eu-west-2, the g6.xlarge machine type is not available.",
		},
		{
			name: "Should fail if machine type in high availability additional worker node pool is not available in at least 3 zones",
			zones: map[string][]string{
				"m6i.large": {"eu-west-2a", "eu-west-2b", "eu-west-2c", "eu-west-2d"},
				"g6.xlarge": {"eu-west-2a", "eu-west-2b"},
			},
			additionalWorkerNodePools: additionalWorkerNodePools,
			expectedError:             "In the eu-west-2, the machine types: g6.xlarge (used in worker node pools: name-1) are not available in 3 zones. If you want to use this machine types, set HA to false.",
		},
		{
			name: "Should fail if machine types in high availability additional worker node pools are not available in at least 3 zones",
			zones: map[string][]string{
				"m6i.large":   {"eu-west-2a", "eu-west-2b", "eu-west-2c", "eu-west-2d"},
				"g6.xlarge":   {"eu-west-2a", "eu-west-2b"},
				"g4dn.xlarge": {"eu-west-2a", "eu-west-2b"},
			},
			additionalWorkerNodePools: `[{"name": "name-1", "machineType": "g6.xlarge", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}, {"name": "name-2", "machineType": "g6.xlarge", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}, {"name": "name-3", "machineType": "g4dn.xlarge", "haZones": true, "autoScalerMin": 3, "autoScalerMax": 20}]`,
			expectedError:             "In the eu-west-2, the machine types: g6.xlarge (used in worker node pools: name-1, name-2), g4dn.xlarge (used in worker node pools: name-3) are not available in 3 zones. If you want to use this machine types, set HA to false.",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
				fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, fixture.NewProviderSpecWithZonesDiscovery(t, true), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil,
				rulesService, fixture.CreateGardenerClientWithCredentialsBindings(), fixture.NewFakeFactory(tc.zones, tc.awsError), blocklist.OperationBlocklist{})

			// when
			_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
				ServiceID:       "",
				PlanID:          broker.AWSPlanID,
				RawParameters:   json.RawMessage(fmt.Sprintf(`{"machineType": "%s", "additionalWorkerNodePools": %s}`, "m6i.large", tc.additionalWorkerNodePools)),
				PreviousValues:  domain.PreviousValues{},
				RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
				MaintenanceInfo: nil,
			}, true)

			// then
			assert.EqualError(t, err, tc.expectedError)
		})
	}
}

func TestUpdateClusterName(t *testing.T) {
	for tn, tc := range map[string]struct {
		parameters    string
		expectedError error
	}{
		"Missing name": {
			parameters:    "",
			expectedError: nil,
		},
		"Null name": {
			parameters:    `{"name": null}`,
			expectedError: fmt.Errorf("while validating update parameters: at '/name': got null, want string"),
		},
		"Empty name": {
			parameters:    `{"name": ""}`,
			expectedError: fmt.Errorf("while validating update parameters: at '/name': minLength: got 0, want 1"),
		},
		"Long name": {
			parameters:    fmt.Sprintf(`{"name": "%s"}`, strings.Repeat("A", 65)),
			expectedError: fmt.Errorf("while validating update parameters: at '/name': maxLength: got 65, want 64"),
		},
		"Valid name": {
			parameters:    `{"name": "cluster-testing"}`,
			expectedError: nil,
		},
	} {
		t.Run(tn, func(t *testing.T) {
			// given
			instance := fixture.FixInstance(instanceID)
			instance.ServicePlanID = broker.AWSPlanID
			st := storage.NewMemoryStorage()
			err := st.Instances().Insert(instance)
			require.NoError(t, err)
			err = st.Operations().InsertOperation(fixProvisioningOperation("provisioning01"))
			require.NoError(t, err)

			handler := &handler{}
			q := &automock.Queue{}
			q.On("Add", mock.AnythingOfType("string"))

			kcBuilder := &kcMock.KcBuilder{}
			kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.com", nil)

			svc := broker.NewUpdate(broker.Config{}, st, handler, true, true, false, q, broker.PlansConfig{},
				fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

			// when
			_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
				ServiceID:       "",
				PlanID:          broker.AWSPlanID,
				RawParameters:   json.RawMessage(tc.parameters),
				PreviousValues:  domain.PreviousValues{},
				RawContext:      json.RawMessage("{\"globalaccount_id\":\"globalaccount_id_1\", \"active\":true}"),
				MaintenanceInfo: nil,
			}, true)

			// then
			if tc.expectedError != nil {
				assert.EqualError(t, err, tc.expectedError.Error())
			} else {
				assert.Nil(t, err)
			}
		})
	}
}

func TestUpdateWithoutOperation(t *testing.T) {
	for tn, tc := range map[string]struct {
		initialParameters string
		updateParameters  string

		expectedSync bool
	}{
		"Empty update": {
			initialParameters: `{"machineType":"m5.xlarge","region":"eu-west-1"}`,
			updateParameters:  `{}`,
			expectedSync:      true,
		},
		"Update without change": {
			initialParameters: `{"machineType":"m5.xlarge","region":"eu-west-1"}`,
			updateParameters:  `{"machineType":"m5.xlarge"}`,
			expectedSync:      true,
		},
		"Update with a change": {
			initialParameters: `{"machineType":"m5.xlarge","region":"eu-west-1"}`,
			updateParameters:  `{"machineType":"m5.2xlarge"}`,
			expectedSync:      false,
		},
		"Update with unknown parameter": {
			initialParameters: `{"machineType":"m5.xlarge","region":"eu-west-1"}`,
			updateParameters:  `{"machineType":"m5.xlarge", "foo":"bar"}`,
			expectedSync:      true,
		},
		"Update with additional worker node pool change": {
			initialParameters: `{"machineType":"m5.xlarge","region":"eu-west-1", "additionalWorkerNodePools": []}`,
			updateParameters:  `{                                                "additionalWorkerNodePools": []}`,
			expectedSync:      true,
		},
		"Update with oidc": {
			initialParameters: `{"machineType":"m5.xlarge","region":"eu-west-1", "oidc":{"list": [
            {
                "clientID": "9bd05ed7-a930-44e6-8c79-e6defeb7dec9",
                "groupsClaim": "groups",
                "groupsPrefix": "-",
                "issuerURL": "https://kymatest.accounts400.ondemand.com",
                "signingAlgs": [
                    "RS256"
                ],
                "usernameClaim": "sub",
                "usernamePrefix": "-",
                "requiredClaims": [],
                "encodedJwksArray": ""
            }
        ]}}`,
			updateParameters: `{                                                "oidc":{"list": [
            {
                "clientID": "9bd05ed7-a930-44e6-8c79-e6defeb7dec9",
                "groupsClaim": "groups",
                "groupsPrefix": "-",
                "issuerURL": "https://kymatest.accounts400.ondemand.com",
                "signingAlgs": [
                    "RS256"
                ],
                "usernameClaim": "sub",
                "usernamePrefix": "-",
                "requiredClaims": [],
                "encodedJwksArray": ""
            }
        ]}}`,
			expectedSync: true,
		},
	} {
		t.Run(tn, func(t *testing.T) {
			initialParams := pkg.ProvisioningParametersDTO{}
			require.NoError(t, json.Unmarshal([]byte(tc.initialParameters), &initialParams))
			instance := fixture.FixInstance(instanceID)
			instance.ServicePlanID = broker.AWSPlanID
			provisioningOperation := fixProvisioningOperation("provisioning01")
			provisioningOperation.ProvisioningParameters.Parameters = initialParams
			instance.Parameters = provisioningOperation.ProvisioningParameters
			st := storage.NewMemoryStorage()
			err := st.Instances().Insert(instance)
			require.NoError(t, err)
			err = st.Operations().InsertOperation(provisioningOperation)
			require.NoError(t, err)

			handler := &handler{}
			q := &automock.Queue{}
			q.On("Add", mock.AnythingOfType("string"))

			kcBuilder := &kcMock.KcBuilder{}
			kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.com", nil)

			svc := broker.NewUpdate(broker.Config{SyncEmptyUpdateResponseEnabled: true}, st, handler, true, true, false, q, broker.PlansConfig{},
				fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

			// when
			updateSpec, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
				ServiceID:       "",
				PlanID:          broker.AWSPlanID,
				RawParameters:   json.RawMessage(tc.updateParameters),
				PreviousValues:  domain.PreviousValues{},
				RawContext:      json.RawMessage("{}"),
				MaintenanceInfo: nil,
			}, true)

			// then
			require.NoError(t, err)
			assert.Equal(t, tc.expectedSync, !updateSpec.IsAsync)

		})
	}
}

func TestUpdateWithSMCredentialsAlwaysCreatesOperation(t *testing.T) {
	// A credentials update must always run asynchronously so the cluster-side sap-btp-manager
	// Secret is reconciled, even when the credentials sent match the ones already stored in the
	// DB. The previous sync could have deliberately skipped the Secret (e.g. skip-reconciliation
	// label) or failed to write it, so a repeated identical request must not be answered with a
	// synchronous 200 — it has to create an operation and re-run the sync step.
	initialParams := pkg.ProvisioningParametersDTO{}
	require.NoError(t, json.Unmarshal([]byte(`{"machineType":"m5.xlarge","region":"eu-west-1"}`), &initialParams))
	instance := fixture.FixInstance(instanceID)
	instance.ServicePlanID = broker.AWSPlanID
	provisioningOperation := fixProvisioningOperation("provisioning01")
	provisioningOperation.ProvisioningParameters.Parameters = initialParams
	provisioningOperation.ProvisioningParameters.ErsContext.SMOperatorCredentials = &internal.ServiceManagerOperatorCredentials{
		ClientID:          "original-cid",
		ClientSecret:      "original-secret",
		ServiceManagerURL: "https://sm.original",
		URL:               "https://token.original",
	}
	instance.Parameters = provisioningOperation.ProvisioningParameters
	st := storage.NewMemoryStorage()
	require.NoError(t, st.Instances().Insert(instance))
	require.NoError(t, st.Operations().InsertOperation(provisioningOperation))

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}
	kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.com", nil)

	svc := broker.NewUpdate(broker.Config{SyncEmptyUpdateResponseEnabled: true}, st, handler, true, true, false, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	// when — resend the exact same credentials that are already stored in the DB
	updateSpec, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		PlanID: broker.AWSPlanID,
		RawContext: json.RawMessage(`{"sm_operator_credentials":{
			"clientid":     "original-cid",
			"clientsecret": "original-secret",
			"sm_url":       "https://sm.original",
			"url":          "https://token.original"
		}}`),
	}, true)

	// then — must be async (operation created), not a synchronous 200
	require.NoError(t, err)
	assert.True(t, updateSpec.IsAsync, "credentials update must create an operation even when credentials are unchanged")
}

func TestUpdateWithSMCredentialsRequiresAsync(t *testing.T) {
	// A credentials update must run asynchronously. When the client does not accept an incomplete
	// (asynchronous) response, the broker must reject the request with ErrAsyncRequired rather than
	// creating an operation or answering synchronously.
	initialParams := pkg.ProvisioningParametersDTO{}
	require.NoError(t, json.Unmarshal([]byte(`{"machineType":"m5.xlarge","region":"eu-west-1"}`), &initialParams))
	instance := fixture.FixInstance(instanceID)
	instance.ServicePlanID = broker.AWSPlanID
	provisioningOperation := fixProvisioningOperation("provisioning01")
	provisioningOperation.ProvisioningParameters.Parameters = initialParams
	provisioningOperation.ProvisioningParameters.ErsContext.SMOperatorCredentials = &internal.ServiceManagerOperatorCredentials{
		ClientID:          "original-cid",
		ClientSecret:      "original-secret",
		ServiceManagerURL: "https://sm.original",
		URL:               "https://token.original",
	}
	instance.Parameters = provisioningOperation.ProvisioningParameters
	st := storage.NewMemoryStorage()
	require.NoError(t, st.Instances().Insert(instance))
	require.NoError(t, st.Operations().InsertOperation(provisioningOperation))

	handler := &handler{}
	q := &automock.Queue{}
	kcBuilder := &kcMock.KcBuilder{}
	kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.com", nil)

	svc := broker.NewUpdate(broker.Config{SyncEmptyUpdateResponseEnabled: true}, st, handler, true, true, false, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

	// when — credentials update with asyncAllowed=false
	_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		PlanID: broker.AWSPlanID,
		RawContext: json.RawMessage(`{"sm_operator_credentials":{
			"clientid":     "rotated-cid",
			"clientsecret": "rotated-secret",
			"sm_url":       "https://sm.original",
			"url":          "https://token.original"
		}}`),
	}, false)

	// then — rejected with ErrAsyncRequired; no operation enqueued
	require.Error(t, err)
	assert.Equal(t, apiresponses.ErrAsyncRequired, err)
	q.AssertNotCalled(t, "Add", mock.Anything)
}

func TestUpdateWithoutOperationDependsOnLastOperation(t *testing.T) {
	for tn, tc := range map[string]struct {
		lastOperationState domain.LastOperationState

		expectedSync bool
	}{
		"Last operation finished": {
			lastOperationState: domain.Succeeded,
			expectedSync:       true,
		},
		"Last operation failed": {
			lastOperationState: domain.Failed,
			expectedSync:       false,
		},
		"Last operation in progress": {
			lastOperationState: domain.InProgress,
			expectedSync:       false,
		},
	} {
		t.Run(tn, func(t *testing.T) {
			initialParams := pkg.ProvisioningParametersDTO{}
			require.NoError(t, json.Unmarshal([]byte(`{"machineType":"m5.xlarge","region":"eu-west-1"}`), &initialParams))
			instance := fixture.FixInstance(instanceID)
			instance.ServicePlanID = broker.AWSPlanID
			provisioningOperation := fixProvisioningOperation("provisioning01")
			provisioningOperation.ProvisioningParameters.Parameters = initialParams
			provisioningOperation.CreatedAt = time.Now().Add(-10 * time.Minute)
			instance.Parameters = provisioningOperation.ProvisioningParameters
			st := storage.NewMemoryStorage()
			err := st.Instances().Insert(instance)
			require.NoError(t, err)
			err = st.Operations().InsertOperation(provisioningOperation)
			require.NoError(t, err)

			update := fixUpdateOperation("update01", tc.lastOperationState)
			update.State = tc.lastOperationState
			err = st.Operations().InsertOperation(update)
			require.NoError(t, err)

			handler := &handler{}
			q := &automock.Queue{}
			q.On("Add", mock.AnythingOfType("string"))

			kcBuilder := &kcMock.KcBuilder{}
			kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.com", nil)

			svc := broker.NewUpdate(broker.Config{SyncEmptyUpdateResponseEnabled: true}, st, handler, true, true, false, q, broker.PlansConfig{},
				fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

			// when
			updateSpec, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
				ServiceID:       "",
				PlanID:          broker.AWSPlanID,
				RawParameters:   json.RawMessage(`{"machineType":"m5.xlarge","region":"eu-west-1"}`),
				PreviousValues:  domain.PreviousValues{},
				RawContext:      json.RawMessage("{}"),
				MaintenanceInfo: nil,
			}, true)

			// then
			require.NoError(t, err)
			assert.Equal(t, tc.expectedSync, !updateSpec.IsAsync)

		})
	}
}

func TestZeroFieldsForTrial(t *testing.T) {
	t.Run("should zero out specific fields for trial plan", func(t *testing.T) {
		// given
		st := storage.NewMemoryStorage()
		handler := &handler{}
		q := &automock.Queue{}
		kcBuilder := &kcMock.KcBuilder{}

		svc := broker.NewUpdate(broker.Config{}, st, handler, true, false, true, q, broker.PlansConfig{},
			fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

		params := internal.UpdatingParametersDTO{
			MachineType: ptr.String("m5.large"),
		}
		params.AutoScalerMin = ptr.Integer(5)
		params.AutoScalerMax = ptr.Integer(10)

		details := domain.UpdateDetails{
			PlanID: broker.TrialPlanID,
		}

		// when
		svc.ZeroFieldsForTrialPlan(details, &params)

		// then
		assert.Nil(t, params.AutoScalerMin)
		assert.Nil(t, params.AutoScalerMax)
		assert.Nil(t, params.MachineType)
	})

	t.Run("should not zero out fields for non-trial plan", func(t *testing.T) {
		// given
		st := storage.NewMemoryStorage()
		handler := &handler{}
		q := &automock.Queue{}
		kcBuilder := &kcMock.KcBuilder{}

		svc := broker.NewUpdate(broker.Config{}, st, handler, true, false, true, q, broker.PlansConfig{},
			fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

		expectedMin := ptr.Integer(5)
		expectedMax := ptr.Integer(10)
		expectedMachineType := ptr.String("m5.large")

		params := internal.UpdatingParametersDTO{
			MachineType: expectedMachineType,
		}
		params.AutoScalerMin = expectedMin
		params.AutoScalerMax = expectedMax

		details := domain.UpdateDetails{
			PlanID: broker.AWSPlanID,
		}

		// when
		svc.ZeroFieldsForTrialPlan(details, &params)

		// then
		assert.Equal(t, expectedMin, params.AutoScalerMin)
		assert.Equal(t, expectedMax, params.AutoScalerMax)
		assert.Equal(t, expectedMachineType, params.MachineType)
	})
}

func TestGvisorUpdate(t *testing.T) {
	const awsMachineType = "m6i.large"
	const awsPoolName = "pool-1"
	const awsPoolWithGvisorFmt = `[{"name": "%s", "machineType": "%s", "haZones": false, "autoScalerMin": 1, "autoScalerMax": 3, "gvisor": {"enabled": %t}}]`

	awsPoolWithGvisorEnabled := fmt.Sprintf(awsPoolWithGvisorFmt, awsPoolName, awsMachineType, true)
	awsPoolWithGvisorDisabled := fmt.Sprintf(awsPoolWithGvisorFmt, awsPoolName, awsMachineType, false)

	for tn, tc := range map[string]struct {
		rawParameters   string
		gvisorWhitelist whitelist.Set
		expectedErrMsg  string
	}{
		"main worker gvisor enabled, account whitelisted": {
			rawParameters:   `{"gvisor": {"enabled": true}}`,
			gvisorWhitelist: whitelist.Set{globalAccountID: {}},
			expectedErrMsg:  "",
		},
		"main worker gvisor enabled, account not whitelisted": {
			rawParameters:   `{"gvisor": {"enabled": true}}`,
			gvisorWhitelist: whitelist.Set{},
			expectedErrMsg:  broker.GvisorNotAvailableForAccountMsg,
		},
		"main worker gvisor disabled, account not whitelisted": {
			rawParameters:   `{"gvisor": {"enabled": false}}`,
			gvisorWhitelist: whitelist.Set{},
			expectedErrMsg:  "",
		},
		"gvisor absent, whitelist empty": {
			rawParameters:   `{"machineType": "m6i.large"}`,
			gvisorWhitelist: whitelist.Set{},
			expectedErrMsg:  "",
		},
		"AWNP gvisor enabled, account whitelisted": {
			rawParameters:   fmt.Sprintf(`{"additionalWorkerNodePools": %s}`, awsPoolWithGvisorEnabled),
			gvisorWhitelist: whitelist.Set{globalAccountID: {}},
			expectedErrMsg:  "",
		},
		"AWNP gvisor enabled, account not whitelisted": {
			rawParameters:   fmt.Sprintf(`{"additionalWorkerNodePools": %s}`, awsPoolWithGvisorEnabled),
			gvisorWhitelist: whitelist.Set{},
			expectedErrMsg:  broker.GvisorNotAvailableForAccountMsg,
		},
		"AWNP gvisor disabled, account not whitelisted": {
			rawParameters:   fmt.Sprintf(`{"additionalWorkerNodePools": %s}`, awsPoolWithGvisorDisabled),
			gvisorWhitelist: whitelist.Set{},
			expectedErrMsg:  "",
		},
		"main and AWNP gvisor enabled, account whitelisted": {
			rawParameters:   fmt.Sprintf(`{"gvisor": {"enabled": true}, "additionalWorkerNodePools": %s}`, awsPoolWithGvisorEnabled),
			gvisorWhitelist: whitelist.Set{globalAccountID: {}},
			expectedErrMsg:  "",
		},
		"main and AWNP gvisor enabled, account not whitelisted": {
			rawParameters:   fmt.Sprintf(`{"gvisor": {"enabled": true}, "additionalWorkerNodePools": %s}`, awsPoolWithGvisorEnabled),
			gvisorWhitelist: whitelist.Set{},
			expectedErrMsg:  broker.GvisorNotAvailableForAccountMsg,
		},
		"main gvisor enabled and AWNP gvisor disabled, account not whitelisted": {
			rawParameters:   fmt.Sprintf(`{"gvisor": {"enabled": true}, "additionalWorkerNodePools": %s}`, awsPoolWithGvisorDisabled),
			gvisorWhitelist: whitelist.Set{},
			expectedErrMsg:  broker.GvisorNotAvailableForAccountMsg,
		},
		"main gvisor disabled and AWNP gvisor enabled, account not whitelisted": {
			rawParameters:   fmt.Sprintf(`{"gvisor": {"enabled": false}, "additionalWorkerNodePools": %s}`, awsPoolWithGvisorEnabled),
			gvisorWhitelist: whitelist.Set{},
			expectedErrMsg:  broker.GvisorNotAvailableForAccountMsg,
		},
		"main and AWNP gvisor disabled, account not whitelisted": {
			rawParameters:   fmt.Sprintf(`{"gvisor": {"enabled": false}, "additionalWorkerNodePools": %s}`, awsPoolWithGvisorDisabled),
			gvisorWhitelist: whitelist.Set{},
			expectedErrMsg:  "",
		},
	} {
		t.Run(tn, func(t *testing.T) {
			// given
			brokerCfg := broker.Config{GvisorEnabled: true}
			instance := fixture.FixInstance(instanceID)
			instance.ServicePlanID = broker.AWSPlanID
			st := storage.NewMemoryStorage()
			err := st.Instances().Insert(instance)
			require.NoError(t, err)
			err = st.Operations().InsertOperation(fixProvisioningOperation("provisioning01"))
			require.NoError(t, err)

			handler := &handler{}
			q := &automock.Queue{}
			q.On("Add", mock.AnythingOfType("string"))
			kcBuilder := &kcMock.KcBuilder{}
			kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.com", nil)

			svc := broker.NewUpdate(brokerCfg, st, handler, true, true, false, q, broker.PlansConfig{},
				fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient,
				newProviderSpec(t), newPlanSpec(t), imConfigFixture,
				newSchemaServiceWithBrokerConfig(t, brokerCfg),
				nil, nil, tc.gvisorWhitelist, nil, nil, nil, blocklist.OperationBlocklist{})

			// when
			_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
				ServiceID:     "",
				PlanID:        broker.AWSPlanID,
				RawParameters: json.RawMessage(tc.rawParameters),
				RawContext:    json.RawMessage(fmt.Sprintf(`{"globalaccount_id": "%s", "active": true}`, globalAccountID)),
			}, true)

			// then
			if tc.expectedErrMsg != "" {
				assert.EqualError(t, err, tc.expectedErrMsg)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestUpdateBlocklist(t *testing.T) {
	writeBlocklistYAML := func(t *testing.T, content string) string {
		t.Helper()
		f, err := os.CreateTemp("", "blocklist-*.yaml")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.Remove(f.Name()) })
		_, err = f.WriteString(content)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		return f.Name()
	}

	newUpdateSvc := func(t *testing.T, st storage.BrokerStorage, bl blocklist.OperationBlocklist) *broker.UpdateEndpoint {
		q := &automock.Queue{}
		q.On("Add", mock.AnythingOfType("string"))
		kcBuilder := &kcMock.KcBuilder{}
		return broker.NewUpdate(broker.Config{}, st, &handler{}, true, false, true, q, broker.PlansConfig{},
			nil, fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient,
			nil, nil, imConfigFixture, newSchemaService(t), nil, nil, nil, nil, nil, nil, bl)
	}

	t.Run("update is blocked for aws plan", func(t *testing.T) {
		// given
		st := storage.NewMemoryStorage()
		instance := internal.Instance{
			InstanceID:    instanceID,
			ServicePlanID: broker.AWSPlanID,
			Parameters:    internal.ProvisioningParameters{PlanID: broker.AWSPlanID},
		}
		require.NoError(t, st.Instances().Insert(instance))
		require.NoError(t, st.Operations().InsertOperation(fixProvisioningOperation("01")))

		path := writeBlocklistYAML(t, `update: '"aws updates are blocked","plan=aws"'`)
		bl, err := blocklist.ReadFromFile(path)
		require.NoError(t, err)
		bl, err = bl.WithPlanValidator(broker.AvailablePlans)
		require.NoError(t, err)

		svc := newUpdateSvc(t, st, bl)

		// when
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:  "",
			PlanID:     broker.AWSPlanID,
			RawContext: json.RawMessage(fmt.Sprintf(`{"globalaccount_id": "%s", "active": true}`, globalAccountID)),
		}, true)

		// then
		require.Error(t, err)
		assert.Contains(t, err.Error(), "aws updates are blocked")
	})

	t.Run("update is allowed for non-blocked plan", func(t *testing.T) {
		// given
		st := storage.NewMemoryStorage()
		instance := internal.Instance{
			InstanceID:    instanceID,
			ServicePlanID: broker.AWSPlanID,
			Parameters:    internal.ProvisioningParameters{PlanID: broker.AWSPlanID},
		}
		require.NoError(t, st.Instances().Insert(instance))
		require.NoError(t, st.Operations().InsertOperation(fixProvisioningOperation("01")))

		path := writeBlocklistYAML(t, `update: '"blocked","plan=gcp"'`)
		bl, err := blocklist.ReadFromFile(path)
		require.NoError(t, err)
		bl, err = bl.WithPlanValidator(broker.AvailablePlans)
		require.NoError(t, err)

		svc := newUpdateSvc(t, st, bl)

		// when
		_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
			ServiceID:  "",
			PlanID:     broker.AWSPlanID,
			RawContext: json.RawMessage(fmt.Sprintf(`{"globalaccount_id": "%s", "active": true}`, globalAccountID)),
		}, true)

		// then
		require.NoError(t, err)
	})
}

func TestUpdateEndpoint_AdditionalVolumeSizeGiPersistedToInstance(t *testing.T) {
	// A first update sets additionalVolumeSizeGi. A second update changes only the machine type.
	// The second update must carry the persisted additionalVolumeSizeGi from instance.Parameters,
	// otherwise the step cannot add it to the recomputed base volume.
	instance := internal.Instance{
		InstanceID:    instanceID,
		ServicePlanID: broker.AWSPlanID,
		Parameters: internal.ProvisioningParameters{
			PlanID: broker.AWSPlanID,
			ErsContext: internal.ERSContext{
				Active: ptr.Bool(true),
			},
		},
	}
	st := storage.NewMemoryStorage()
	require.NoError(t, st.Instances().Insert(instance))
	require.NoError(t, st.Operations().InsertOperation(fixProvisioningOperation("01")))

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}
	svc := broker.NewUpdate(
		broker.Config{AdditionalVolumeSizeGIPlans: broker.StringList{broker.AWSPlanName}},
		st, handler, true, false, true, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder,
		fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t),
		nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{},
	)

	additionalVolumeSizeGi := 20
	_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:     "",
		PlanID:        broker.AWSPlanID,
		RawParameters: json.RawMessage(`{"machineType":"m5.xlarge","additionalVolumeSizeGi":20}`),
		RawContext:    json.RawMessage(`{"active":true}`),
	}, true)
	require.NoError(t, err)

	updated, err := st.Instances().GetByID(instanceID)
	require.NoError(t, err)
	require.NotNil(t, updated.Parameters.Parameters.AdditionalVolumeSizeGi, "additionalVolumeSizeGi must be persisted to instance after first update")
	assert.Equal(t, additionalVolumeSizeGi, *updated.Parameters.Parameters.AdditionalVolumeSizeGi)
}

func TestUpdateEndpoint_AdditionalVolumeSizeGi_NegativeValueRejected(t *testing.T) {
	instance := internal.Instance{
		InstanceID:    instanceID,
		ServicePlanID: broker.AWSPlanID,
		Parameters: internal.ProvisioningParameters{
			PlanID: broker.AWSPlanID,
			ErsContext: internal.ERSContext{
				Active: ptr.Bool(true),
			},
		},
	}
	st := storage.NewMemoryStorage()
	require.NoError(t, st.Instances().Insert(instance))
	provisioning := fixProvisioningOperation("01")
	provisioning.ProviderValues = &internal.ProviderValues{ProviderType: "aws"}
	require.NoError(t, st.Operations().InsertOperation(provisioning))

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}
	svc := broker.NewUpdate(
		broker.Config{AdditionalVolumeSizeGIPlans: broker.StringList{broker.AWSPlanName}},
		st, handler, true, false, true, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder,
		fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t),
		nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{},
	)

	_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		PlanID:        broker.AWSPlanID,
		RawParameters: json.RawMessage(`{"additionalVolumeSizeGi": -5}`),
		RawContext:    json.RawMessage(`{"active":true}`),
	}, true)

	require.Error(t, err)
	apierr, ok := err.(*apiresponses.FailureResponse)
	require.True(t, ok, "expected FailureResponse")
	assert.Equal(t, http.StatusUnprocessableEntity, apierr.ValidatedStatusCode(nil))
}

func TestUpdateEndpoint_AdditionalVolumeSizeGi_RejectedForExcludedPlan(t *testing.T) {
	instance := internal.Instance{
		InstanceID:    instanceID,
		ServicePlanID: broker.AzureLitePlanID,
		Parameters: internal.ProvisioningParameters{
			PlanID: broker.AzureLitePlanID,
			ErsContext: internal.ERSContext{
				Active: ptr.Bool(true),
			},
		},
	}
	st := storage.NewMemoryStorage()
	require.NoError(t, st.Instances().Insert(instance))
	provisioning := fixProvisioningOperation("01")
	provisioning.ProviderValues = &internal.ProviderValues{ProviderType: "azure"}
	require.NoError(t, st.Operations().InsertOperation(provisioning))

	handler := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}
	// AdditionalVolumeSizeGIPlans contains only aws — azure_lite is excluded
	svc := broker.NewUpdate(
		broker.Config{AdditionalVolumeSizeGIPlans: broker.StringList{broker.AWSPlanName}},
		st, handler, true, false, true, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder,
		fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t),
		nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{},
	)

	_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		PlanID:        broker.AzureLitePlanID,
		RawParameters: json.RawMessage(`{"additionalVolumeSizeGi": 10}`),
		RawContext:    json.RawMessage(`{"active":true}`),
	}, true)

	require.Error(t, err)
	apierr, ok := err.(*apiresponses.FailureResponse)
	require.True(t, ok, "expected FailureResponse")
	assert.Equal(t, http.StatusBadRequest, apierr.ValidatedStatusCode(nil))
}

func TestUpdateAuditLogAccessForPlan(t *testing.T) {
	for tn, tc := range map[string]struct {
		planID         string
		rawParameters  string
		expectedErrMsg string
	}{
		"audit log access enabled for trial plan": {
			planID:         broker.TrialPlanID,
			rawParameters:  `{"auditLogAccess": true}`,
			expectedErrMsg: "Audit Log Access is not available for trial plan.",
		},
		"audit log access enabled for free plan": {
			planID:         broker.FreemiumPlanID,
			rawParameters:  `{"auditLogAccess": true}`,
			expectedErrMsg: "Audit Log Access is not available for free plan.",
		},
	} {
		t.Run(tn, func(t *testing.T) {
			// given
			brokerCfg := broker.Config{AuditLogAccess: true}
			instance := fixture.FixInstance(instanceID)
			instance.ServicePlanID = tc.planID
			st := storage.NewMemoryStorage()
			err := st.Instances().Insert(instance)
			require.NoError(t, err)
			err = st.Operations().InsertOperation(fixProvisioningOperation("provisioning01"))
			require.NoError(t, err)

			handler := &handler{}
			q := &automock.Queue{}
			q.On("Add", mock.AnythingOfType("string"))
			kcBuilder := &kcMock.KcBuilder{}
			kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.com", nil)

			svc := broker.NewUpdate(brokerCfg, st, handler, true, true, false, q, broker.PlansConfig{},
				fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient,
				newProviderSpec(t), newPlanSpec(t), imConfigFixture,
				newSchemaServiceWithBrokerConfig(t, brokerCfg),
				nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

			// when
			_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
				ServiceID:     "",
				PlanID:        tc.planID,
				RawParameters: json.RawMessage(tc.rawParameters),
				RawContext:    json.RawMessage(fmt.Sprintf(`{"globalaccount_id": "%s", "active": true}`, globalAccountID)),
			}, true)

			// then
			if tc.expectedErrMsg != "" {
				assert.EqualError(t, err, tc.expectedErrMsg)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestUpdateAuditLogAccess(t *testing.T) {
	for tn, tc := range map[string]struct {
		initialAuditLogAccess *bool
		rawParameters         string
		expectError           bool
	}{
		"enable when not set": {
			initialAuditLogAccess: nil,
			rawParameters:         `{"auditLogAccess": true}`,
			expectError:           false,
		},
		"disable when not set": {
			initialAuditLogAccess: nil,
			rawParameters:         `{"auditLogAccess": false}`,
			expectError:           false,
		},
		"enable when disabled": {
			initialAuditLogAccess: ptr.Bool(false),
			rawParameters:         `{"auditLogAccess": true}`,
			expectError:           false,
		},
		"disable when already disabled": {
			initialAuditLogAccess: ptr.Bool(false),
			rawParameters:         `{"auditLogAccess": false}`,
			expectError:           false,
		},
		"enable when already enabled": {
			initialAuditLogAccess: ptr.Bool(true),
			rawParameters:         `{"auditLogAccess": true}`,
			expectError:           false,
		},
		"disable when enabled": {
			initialAuditLogAccess: ptr.Bool(true),
			rawParameters:         `{"auditLogAccess": false}`,
			expectError:           true,
		},
	} {
		t.Run(tn, func(t *testing.T) {
			// given
			instance := fixture.FixInstance(instanceID)
			instance.ServicePlanID = broker.AWSPlanID
			instance.Parameters.Parameters.AuditLogAccess = tc.initialAuditLogAccess

			st := storage.NewMemoryStorage()
			require.NoError(t, st.Instances().Insert(instance))
			provisioning := fixProvisioningOperation("provisioning01")
			provisioning.ProviderValues = &internal.ProviderValues{ProviderType: "aws"}
			require.NoError(t, st.Operations().InsertOperation(provisioning))

			handler := &handler{}
			q := &automock.Queue{}
			q.On("Add", mock.AnythingOfType("string"))
			kcBuilder := &kcMock.KcBuilder{}
			kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.com", nil)

			brokerCfg := broker.Config{AuditLogAccess: true}
			svc := broker.NewUpdate(brokerCfg, st, handler, true, true, false, q, broker.PlansConfig{},
				fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient,
				newProviderSpec(t), newPlanSpec(t), imConfigFixture,
				newSchemaServiceWithBrokerConfig(t, brokerCfg),
				nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

			// when
			_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
				ServiceID:     "",
				PlanID:        broker.AWSPlanID,
				RawParameters: json.RawMessage(tc.rawParameters),
				RawContext:    json.RawMessage(fmt.Sprintf(`{"globalaccount_id": "%s", "active": true}`, globalAccountID)),
			}, true)

			// then
			if tc.expectError {
				require.EqualError(t, err, "Audit Log Access cannot be disabled once enabled.")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func fixValueProvider(t *testing.T) broker.ValuesProvider {
	planSpec := newPlanSpec(t)
	return provider.NewPlanSpecificValuesProvider(
		broker.InfrastructureManager{
			DefaultGardenerShootPurpose:  "production",
			DefaultTrialProvider:         pkg.AWS,
			MultiZoneCluster:             true,
			ControlPlaneFailureTolerance: "",
			UseSmallerMachineTypes:       true,
		}, nil,
		newSchemaService(t), planSpec)
}

func registerCRD() {
	var customResourceDefinition apiextensionsv1.CustomResourceDefinition
	customResourceDefinition.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "apiextensions.k8s.io",
		Version: "v1",
		Kind:    "CustomResourceDefinition",
	})
	fakeKcpK8sClient.Scheme().AddKnownTypeWithName(customResourceDefinition.GroupVersionKind(), &customResourceDefinition)
}

func createCRDs(t *testing.T) {
	createCustomResource := func(gvkName string) {
		var customResourceDefinition apiextensionsv1.CustomResourceDefinition
		gvk, err := customresources.GvkByName(gvkName)
		require.NoError(t, err)
		crdName := fmt.Sprintf("%ss.%s", strings.ToLower(gvk.Kind), gvk.Group)
		customResourceDefinition.SetName(crdName)
		err = fakeKcpK8sClient.Create(context.Background(), &customResourceDefinition)
		require.NoError(t, err)
	}
	createCustomResource(customresources.KymaCr)
	createCustomResource(customresources.GardenerClusterCr)
	createCustomResource(customresources.RuntimeCr)
}

func createFakeCRs(t *testing.T) string {
	runtimeID := uuid.New().String()
	createCustomResource := func(t *testing.T, runtimeID string, crName string) {
		assert.NotNil(t, fakeKcpK8sClient)
		gvk, err := customresources.GvkByName(crName)
		require.NoError(t, err)
		us := unstructured.Unstructured{}
		us.SetGroupVersionKind(gvk)
		us.SetName(runtimeID)
		us.SetNamespace(broker.KcpNamespace)
		err = fakeKcpK8sClient.Create(context.Background(), &us)
		require.NoError(t, err)
	}

	createCustomResource(t, runtimeID, customresources.KymaCr)
	createCustomResource(t, runtimeID, customresources.GardenerClusterCr)
	createCustomResource(t, runtimeID, customresources.RuntimeCr)

	return runtimeID
}

func cleanFakeCRs(t *testing.T, runtimeID string) {
	createCustomResource := func(t *testing.T, id string, crName string) {
		assert.NotNil(t, fakeKcpK8sClient)
		gvk, err := customresources.GvkByName(crName)
		require.NoError(t, err)
		us := unstructured.Unstructured{}
		us.SetGroupVersionKind(gvk)
		us.SetName(runtimeID)
		us.SetNamespace(broker.KcpNamespace)
		err = fakeKcpK8sClient.Delete(context.Background(), &us)
		require.NoError(t, err)
	}

	createCustomResource(t, runtimeID, customresources.KymaCr)
	createCustomResource(t, runtimeID, customresources.GardenerClusterCr)
	createCustomResource(t, runtimeID, customresources.RuntimeCr)
}

func TestUpdateAuditLogAccessTemporaryNotAvailable(t *testing.T) {
	for tn, tc := range map[string]struct {
		flagEnabled           bool
		initialAuditLogAccess *bool
		rawParameters         string
		expectedErrMsg        string
	}{
		"flag enabled, not previously enabled, requesting true: rejected": {
			flagEnabled:           true,
			initialAuditLogAccess: nil,
			rawParameters:         `{"auditLogAccess": true}`,
			expectedErrMsg:        "auditLogAccess option is currently not available",
		},
		"flag enabled, previously enabled, requesting true: allowed": {
			flagEnabled:           true,
			initialAuditLogAccess: ptr.Bool(true),
			rawParameters:         `{"auditLogAccess": true}`,
			expectedErrMsg:        "",
		},
		"flag enabled, not previously enabled, requesting false: allowed": {
			flagEnabled:           true,
			initialAuditLogAccess: nil,
			rawParameters:         `{"auditLogAccess": false}`,
			expectedErrMsg:        "",
		},
		"flag disabled, not previously enabled, requesting true: allowed": {
			flagEnabled:           false,
			initialAuditLogAccess: nil,
			rawParameters:         `{"auditLogAccess": true}`,
			expectedErrMsg:        "",
		},
	} {
		t.Run(tn, func(t *testing.T) {
			// given
			instance := fixture.FixInstance(instanceID)
			instance.ServicePlanID = broker.AWSPlanID
			instance.Parameters.Parameters.AuditLogAccess = tc.initialAuditLogAccess

			st := storage.NewMemoryStorage()
			require.NoError(t, st.Instances().Insert(instance))
			provisioning := fixProvisioningOperation("provisioning01")
			provisioning.ProviderValues = &internal.ProviderValues{ProviderType: "aws"}
			require.NoError(t, st.Operations().InsertOperation(provisioning))

			handler := &handler{}
			q := &automock.Queue{}
			q.On("Add", mock.AnythingOfType("string"))
			kcBuilder := &kcMock.KcBuilder{}
			kcBuilder.On("GetServerURL", mock.Anything).Return("https://kcp.example.com", nil)

			brokerCfg := broker.Config{
				AuditLogAccess:                        true,
				IsAuditLogAccessTemporaryNotAvailable: tc.flagEnabled,
			}
			svc := broker.NewUpdate(brokerCfg, st, handler, true, true, false, q, broker.PlansConfig{},
				fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder, fakeKcpK8sClient,
				newProviderSpec(t), newPlanSpec(t), imConfigFixture,
				newSchemaServiceWithBrokerConfig(t, brokerCfg),
				nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{})

			// when
			_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
				ServiceID:     "",
				PlanID:        broker.AWSPlanID,
				RawParameters: json.RawMessage(tc.rawParameters),
				RawContext:    json.RawMessage(fmt.Sprintf(`{"globalaccount_id": "%s", "active": true}`, globalAccountID)),
			}, true)

			// then
			if tc.expectedErrMsg != "" {
				assert.EqualError(t, err, tc.expectedErrMsg)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// SM operator credentials DB-write tests
// These tests verify that processContext correctly merges SMOperatorCredentials
// into the instance row in the DB — particularly that partial PATCH requests
// (only some credential fields sent) do NOT wipe the existing DB values.
// ---------------------------------------------------------------------------

func newSMCredentialsUpdateSvc(t *testing.T, st storage.BrokerStorage) *broker.UpdateEndpoint {
	t.Helper()
	h := &handler{}
	q := &automock.Queue{}
	q.On("Add", mock.AnythingOfType("string"))
	kcBuilder := &kcMock.KcBuilder{}
	return broker.NewUpdate(
		broker.Config{},
		st, h, true, false, true, q, broker.PlansConfig{},
		fixValueProvider(t), fixLogger(), dashboardConfig, kcBuilder,
		fakeKcpK8sClient, newProviderSpec(t), newPlanSpec(t), imConfigFixture, newSchemaService(t),
		nil, nil, nil, nil, nil, nil, blocklist.OperationBlocklist{},
	)
}

func instanceWithSMCreds(creds *internal.ServiceManagerOperatorCredentials) internal.Instance {
	return internal.Instance{
		InstanceID:    instanceID,
		ServicePlanID: broker.AWSPlanID,
		Parameters: internal.ProvisioningParameters{
			PlanID: broker.AWSPlanID,
			ErsContext: internal.ERSContext{
				Active:                ptr.Bool(true),
				SMOperatorCredentials: creds,
			},
		},
	}
}

func fullSMCreds() *internal.ServiceManagerOperatorCredentials {
	return &internal.ServiceManagerOperatorCredentials{
		ClientID:          "original-cid",
		ClientSecret:      "original-secret",
		ServiceManagerURL: "https://sm.original",
		URL:               "https://token.original",
		XSAppName:         "original-app",
	}
}

func TestUpdateEndpoint_SMCredentials_FullRotation_PersistedToInstanceDB(t *testing.T) {
	// given
	st := storage.NewMemoryStorage()
	require.NoError(t, st.Instances().Insert(instanceWithSMCreds(fullSMCreds())))
	require.NoError(t, st.Operations().InsertOperation(fixProvisioningOperation("01")))
	svc := newSMCredentialsUpdateSvc(t, st)

	// when — PATCH with completely new full credentials
	_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID: "",
		PlanID:    broker.AWSPlanID,
		RawContext: json.RawMessage(`{
			"sm_operator_credentials": {
				"clientid":     "new-cid",
				"clientsecret": "new-secret",
				"sm_url":       "https://sm.new",
				"url":          "https://token.new",
				"xsappname":    "new-app"
			}
		}`),
	}, true)
	require.NoError(t, err)

	// then — all 5 fields updated in DB
	inst, err := st.Instances().GetByID(instanceID)
	require.NoError(t, err)
	creds := inst.Parameters.ErsContext.SMOperatorCredentials
	require.NotNil(t, creds)
	assert.Equal(t, "new-cid", creds.ClientID)
	assert.Equal(t, "new-secret", creds.ClientSecret)
	assert.Equal(t, "https://sm.new", creds.ServiceManagerURL)
	assert.Equal(t, "https://token.new", creds.URL)
	assert.Equal(t, "new-app", creds.XSAppName)
}

func TestUpdateEndpoint_SMCredentials_PartialRotation_OtherFieldsPreservedInDB(t *testing.T) {
	// given
	st := storage.NewMemoryStorage()
	require.NoError(t, st.Instances().Insert(instanceWithSMCreds(fullSMCreds())))
	require.NoError(t, st.Operations().InsertOperation(fixProvisioningOperation("01")))
	svc := newSMCredentialsUpdateSvc(t, st)

	// when — PATCH with only clientsecret (CIS rotates the OAuth2 binding but only
	// sends the changed fields — the other fields are absent/empty in JSON)
	_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:  "",
		PlanID:     broker.AWSPlanID,
		RawContext: json.RawMessage(`{"sm_operator_credentials":{"clientsecret":"rotated-secret"}}`),
	}, true)
	require.NoError(t, err)

	// then — clientsecret updated, all other fields preserved in DB
	inst, err := st.Instances().GetByID(instanceID)
	require.NoError(t, err)
	creds := inst.Parameters.ErsContext.SMOperatorCredentials
	require.NotNil(t, creds)
	assert.Equal(t, "original-cid", creds.ClientID, "clientid must NOT be wiped by partial PATCH")
	assert.Equal(t, "rotated-secret", creds.ClientSecret)
	assert.Equal(t, "https://sm.original", creds.ServiceManagerURL, "sm_url must NOT be wiped")
	assert.Equal(t, "https://token.original", creds.URL, "url must NOT be wiped")
	assert.Equal(t, "original-app", creds.XSAppName, "xsappname must NOT be wiped")
}

func TestUpdateEndpoint_SMCredentials_PartialRotation_OnlyClientID(t *testing.T) {
	st := storage.NewMemoryStorage()
	require.NoError(t, st.Instances().Insert(instanceWithSMCreds(fullSMCreds())))
	require.NoError(t, st.Operations().InsertOperation(fixProvisioningOperation("01")))
	svc := newSMCredentialsUpdateSvc(t, st)

	_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:  "",
		PlanID:     broker.AWSPlanID,
		RawContext: json.RawMessage(`{"sm_operator_credentials":{"clientid":"rotated-cid"}}`),
	}, true)
	require.NoError(t, err)

	inst, err := st.Instances().GetByID(instanceID)
	require.NoError(t, err)
	creds := inst.Parameters.ErsContext.SMOperatorCredentials
	require.NotNil(t, creds)
	assert.Equal(t, "rotated-cid", creds.ClientID)
	assert.Equal(t, "original-secret", creds.ClientSecret, "clientsecret must NOT be wiped")
	assert.Equal(t, "https://sm.original", creds.ServiceManagerURL)
	assert.Equal(t, "https://token.original", creds.URL)
}

func TestUpdateEndpoint_SMCredentials_NilInPATCH_ExistingCredsPreserved(t *testing.T) {
	// No sm_operator_credentials in PATCH — existing creds must be untouched.
	st := storage.NewMemoryStorage()
	require.NoError(t, st.Instances().Insert(instanceWithSMCreds(fullSMCreds())))
	require.NoError(t, st.Operations().InsertOperation(fixProvisioningOperation("01")))
	svc := newSMCredentialsUpdateSvc(t, st)

	_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:  "",
		PlanID:     broker.AWSPlanID,
		RawContext: json.RawMessage(`{"active":true}`),
	}, true)
	require.NoError(t, err)

	inst, err := st.Instances().GetByID(instanceID)
	require.NoError(t, err)
	creds := inst.Parameters.ErsContext.SMOperatorCredentials
	require.NotNil(t, creds)
	assert.Equal(t, "original-cid", creds.ClientID)
	assert.Equal(t, "original-secret", creds.ClientSecret)
	assert.Equal(t, "https://sm.original", creds.ServiceManagerURL)
	assert.Equal(t, "https://token.original", creds.URL)
}

func TestUpdateEndpoint_SMCredentials_EmptyStructInPATCH_ExistingCredsPreserved(t *testing.T) {
	// {"sm_operator_credentials":{}} — pointer non-nil, all fields empty string.
	// Must not wipe existing creds.
	st := storage.NewMemoryStorage()
	require.NoError(t, st.Instances().Insert(instanceWithSMCreds(fullSMCreds())))
	require.NoError(t, st.Operations().InsertOperation(fixProvisioningOperation("01")))
	svc := newSMCredentialsUpdateSvc(t, st)

	_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:  "",
		PlanID:     broker.AWSPlanID,
		RawContext: json.RawMessage(`{"sm_operator_credentials":{}}`),
	}, true)
	require.NoError(t, err)

	inst, err := st.Instances().GetByID(instanceID)
	require.NoError(t, err)
	creds := inst.Parameters.ErsContext.SMOperatorCredentials
	require.NotNil(t, creds)
	assert.Equal(t, "original-cid", creds.ClientID)
	assert.Equal(t, "original-secret", creds.ClientSecret)
	assert.Equal(t, "https://sm.original", creds.ServiceManagerURL)
	assert.Equal(t, "https://token.original", creds.URL)
}

func TestUpdateEndpoint_SMCredentials_NilExistingCreds_FullCredsSet(t *testing.T) {
	// Instance was provisioned without SM creds. First PATCH with full creds must set all fields.
	st := storage.NewMemoryStorage()
	require.NoError(t, st.Instances().Insert(instanceWithSMCreds(nil)))
	require.NoError(t, st.Operations().InsertOperation(fixProvisioningOperation("01")))
	svc := newSMCredentialsUpdateSvc(t, st)

	_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID: "",
		PlanID:    broker.AWSPlanID,
		RawContext: json.RawMessage(`{
			"sm_operator_credentials": {
				"clientid":     "first-cid",
				"clientsecret": "first-secret",
				"sm_url":       "https://sm.first",
				"url":          "https://token.first"
			}
		}`),
	}, true)
	require.NoError(t, err)

	inst, err := st.Instances().GetByID(instanceID)
	require.NoError(t, err)
	creds := inst.Parameters.ErsContext.SMOperatorCredentials
	require.NotNil(t, creds)
	assert.Equal(t, "first-cid", creds.ClientID)
	assert.Equal(t, "first-secret", creds.ClientSecret)
	assert.Equal(t, "https://sm.first", creds.ServiceManagerURL)
	assert.Equal(t, "https://token.first", creds.URL)
}

func TestUpdateEndpoint_SMCredentials_MultiplePartialPatches_AccumulateCorrectly(t *testing.T) {
	// Two sequential partial PATCHes: first rotates clientsecret, second rotates sm_url.
	// After both, the DB row must have the original clientid + new clientsecret + new sm_url.
	st := storage.NewMemoryStorage()
	require.NoError(t, st.Instances().Insert(instanceWithSMCreds(fullSMCreds())))
	require.NoError(t, st.Operations().InsertOperation(fixProvisioningOperation("01")))
	svc := newSMCredentialsUpdateSvc(t, st)

	// first PATCH: rotate clientsecret
	_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:  "",
		PlanID:     broker.AWSPlanID,
		RawContext: json.RawMessage(`{"sm_operator_credentials":{"clientsecret":"secret-v2"}}`),
	}, true)
	require.NoError(t, err)

	// second PATCH: rotate sm_url
	_, err = svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		ServiceID:  "",
		PlanID:     broker.AWSPlanID,
		RawContext: json.RawMessage(`{"sm_operator_credentials":{"sm_url":"https://sm.v2"}}`),
	}, true)
	require.NoError(t, err)

	inst, err := st.Instances().GetByID(instanceID)
	require.NoError(t, err)
	creds := inst.Parameters.ErsContext.SMOperatorCredentials
	require.NotNil(t, creds)
	assert.Equal(t, "original-cid", creds.ClientID, "clientid must survive both patches")
	assert.Equal(t, "secret-v2", creds.ClientSecret, "clientsecret from first patch must be kept")
	assert.Equal(t, "https://sm.v2", creds.ServiceManagerURL, "sm_url from second patch must be applied")
	assert.Equal(t, "https://token.original", creds.URL, "url must survive both patches")
}

// smCredentialsUpdateActions returns only the SM-credentials-update actions recorded for the instance.
func smCredentialsUpdateActions(t *testing.T, st storage.BrokerStorage) []pkg.Action {
	t.Helper()
	all, err := st.Actions().ListActionsByInstanceID(instanceID)
	require.NoError(t, err)
	var filtered []pkg.Action
	for _, a := range all {
		if a.Type == pkg.SMCredentialsUpdateActionType {
			filtered = append(filtered, a)
		}
	}
	return filtered
}

func TestUpdateEndpoint_SMCredentials_FullRotation_RecordsActionWithAllFields(t *testing.T) {
	// given
	st := storage.NewMemoryStorage()
	require.NoError(t, st.Instances().Insert(instanceWithSMCreds(fullSMCreds())))
	require.NoError(t, st.Operations().InsertOperation(fixProvisioningOperation("01")))
	svc := newSMCredentialsUpdateSvc(t, st)

	// when — PATCH rotates every field
	_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		PlanID: broker.AWSPlanID,
		RawContext: json.RawMessage(`{
			"sm_operator_credentials": {
				"clientid":     "new-cid",
				"clientsecret": "new-secret",
				"sm_url":       "https://sm.new",
				"url":          "https://token.new",
				"xsappname":    "new-app"
			}
		}`),
	}, true)
	require.NoError(t, err)

	// then — exactly one action listing all five changed fields
	actions := smCredentialsUpdateActions(t, st)
	require.Len(t, actions, 1)
	assert.Contains(t, actions[0].Message, "ClientID")
	assert.Contains(t, actions[0].Message, "ClientSecret")
	assert.Contains(t, actions[0].Message, "ServiceManagerURL")
	assert.Contains(t, actions[0].Message, "URL")
	assert.Contains(t, actions[0].Message, "XSAppName")
}

func TestUpdateEndpoint_SMCredentials_PartialRotation_RecordsActionWithOnlyChangedField(t *testing.T) {
	// given
	st := storage.NewMemoryStorage()
	require.NoError(t, st.Instances().Insert(instanceWithSMCreds(fullSMCreds())))
	require.NoError(t, st.Operations().InsertOperation(fixProvisioningOperation("01")))
	svc := newSMCredentialsUpdateSvc(t, st)

	// when — PATCH rotates only clientsecret
	_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		PlanID:     broker.AWSPlanID,
		RawContext: json.RawMessage(`{"sm_operator_credentials":{"clientsecret":"rotated-secret"}}`),
	}, true)
	require.NoError(t, err)

	// then — action lists only ClientSecret, no other field
	actions := smCredentialsUpdateActions(t, st)
	require.Len(t, actions, 1)
	assert.Contains(t, actions[0].Message, "ClientSecret")
	assert.NotContains(t, actions[0].Message, "ClientID")
	assert.NotContains(t, actions[0].Message, "ServiceManagerURL")
	assert.NotContains(t, actions[0].Message, "XSAppName")
}

func TestUpdateEndpoint_SMCredentials_NoChange_RecordsNoAction(t *testing.T) {
	// given
	st := storage.NewMemoryStorage()
	require.NoError(t, st.Instances().Insert(instanceWithSMCreds(fullSMCreds())))
	require.NoError(t, st.Operations().InsertOperation(fixProvisioningOperation("01")))
	svc := newSMCredentialsUpdateSvc(t, st)

	// when — PATCH resends the identical credentials (no field actually differs)
	_, err := svc.Update(context.Background(), instanceID, domain.UpdateDetails{
		PlanID: broker.AWSPlanID,
		RawContext: json.RawMessage(`{
			"sm_operator_credentials": {
				"clientid":     "original-cid",
				"clientsecret": "original-secret",
				"sm_url":       "https://sm.original",
				"url":          "https://token.original",
				"xsappname":    "original-app"
			}
		}`),
	}, true)
	require.NoError(t, err)

	// then — no SM credentials action is recorded
	actions := smCredentialsUpdateActions(t, st)
	assert.Empty(t, actions)
}
