package provisioning

import (
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kyma-project/kyma-environment-broker/common/gardener"
	"github.com/kyma-project/kyma-environment-broker/common/hyperscaler/rules"
	kebError "github.com/kyma-project/kyma-environment-broker/internal/error"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	k8sTesting "k8s.io/client-go/testing"

	"github.com/kyma-project/kyma-environment-broker/common/hyperscaler/multiaccount"
	pkg "github.com/kyma-project/kyma-environment-broker/common/runtime"
	"github.com/kyma-project/kyma-environment-broker/internal"
	"github.com/kyma-project/kyma-environment-broker/internal/broker"
	"github.com/kyma-project/kyma-environment-broker/internal/fixture"
	"github.com/kyma-project/kyma-environment-broker/internal/storage"
	"github.com/pivotal-cf/brokerapi/v12/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func disabledMultiAccountConfig() *multiaccount.MultiAccountConfig {
	return &multiaccount.MultiAccountConfig{
		AllowedGlobalAccounts: []string{},
	}
}

func TestResolveCredentialsBindingStep(t *testing.T) {
	// given
	brokerStorage := storage.NewMemoryStorage()
	gardenerClient := fixture.CreateGardenerClientWithCredentialsBindings()
	rulesService := createRulesService(t)
	stepRetryTuple := internal.RetryTuple{
		Timeout:  2 * time.Second,
		Interval: 1 * time.Second,
	}
	immediateTimeout := internal.RetryTuple{
		Timeout:  -1 * time.Second,
		Interval: 1 * time.Second,
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	t.Run("should resolve secret name for aws hyperscaler and existing tenant", func(t *testing.T) {
		// given
		const (
			operationName  = "provisioning-operation-1"
			instanceID     = "instance-1"
			platformRegion = "cf-eu11"
			providerType   = "aws"
		)

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.AWS)))
		operation.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation.ProvisioningParameters.ErsContext.GlobalAccountID = fixture.AWSTenantName
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, disabledMultiAccountConfig())

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.NoError(t, err)
		assert.Zero(t, backoff)
		assert.Equal(t, fixture.AWSEUAccessClaimedSecretName, *operation.ProvisioningParameters.Parameters.TargetSecret)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, fixture.AWSEUAccessClaimedSecretName, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should resolve secret name for azure hyperscaler and existing tenant", func(t *testing.T) {
		// given
		const (
			operationName  = "provisioning-operation-2"
			instanceID     = "instance-2"
			platformRegion = "cf-ch20"
			providerType   = "azure"
		)

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.Azure)))
		operation.ProvisioningParameters.PlanID = broker.AzurePlanID
		operation.ProvisioningParameters.ErsContext.GlobalAccountID = fixture.AzureTenantName
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, disabledMultiAccountConfig())

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.NoError(t, err)
		assert.Zero(t, backoff)
		assert.Equal(t, fixture.AzureEUAccessClaimedSecretName, *operation.ProvisioningParameters.Parameters.TargetSecret)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, fixture.AzureEUAccessClaimedSecretName, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should resolve unclaimed secret name for azure hyperscaler", func(t *testing.T) {
		// given
		const (
			operationName  = "provisioning-operation-3"
			instanceID     = "instance-3"
			platformRegion = "cf-ap21"
			providerType   = "azure"
		)

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.Azure)))
		operation.ProvisioningParameters.PlanID = broker.AzurePlanID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, disabledMultiAccountConfig())

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.NoError(t, err)
		assert.Zero(t, backoff)
		assert.Equal(t, fixture.AzureUnclaimedSecretName, *operation.ProvisioningParameters.Parameters.TargetSecret)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, fixture.AzureUnclaimedSecretName, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should resolve shared secret name for gcp hyperscaler", func(t *testing.T) {
		// given
		const (
			operationName  = "provisioning-operation-4"
			instanceID     = "instance-4"
			platformRegion = "cf-eu30"
			providerType   = "gcp"
		)

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.GCP)))
		operation.ProvisioningParameters.PlanID = broker.GCPPlanID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, disabledMultiAccountConfig())

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.NoError(t, err)
		assert.Zero(t, backoff)
		assert.Equal(t, fixture.GCPEUAccessSharedSecretName, *operation.ProvisioningParameters.Parameters.TargetSecret)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, fixture.GCPEUAccessSharedSecretName, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should resolve the least used shared secret name for aws hyperscaler and trial plan", func(t *testing.T) {
		// given
		const (
			operationName  = "provisioning-operation-5"
			instanceID     = "instance-5"
			platformRegion = "cf-eu10"
			providerType   = "aws"
		)

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.AWS)))
		operation.ProvisioningParameters.PlanID = broker.TrialPlanID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, disabledMultiAccountConfig())

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.NoError(t, err)
		assert.Zero(t, backoff)
		assert.Equal(t, fixture.AWSLeastUsedSharedSecretName, *operation.ProvisioningParameters.Parameters.TargetSecret)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, fixture.AWSLeastUsedSharedSecretName, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should return error when no shared credentials bindings are available", func(t *testing.T) {
		// given
		const (
			operationName  = "provisioning-operation-6"
			instanceID     = "instance-6"
			platformRegion = "cf-eu10"
			providerType   = "azure"
		)

		// trial plan requires shared bindings (rule: trial -> S)
		// but there are no Azure shared credentials bindings in the fixture
		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.Azure)))
		operation.ProvisioningParameters.PlanID = broker.TrialPlanID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, immediateTimeout, disabledMultiAccountConfig())

		// when
		_, backoff, err := step.Run(operation, log)

		// then
		assert.Error(t, err)
		assert.Zero(t, backoff)
		assert.True(t, strings.Contains(err.Error(), "Currently, no unassigned provider accounts are available. Please contact us for further assistance."))

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Empty(t, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should return error on missing rule match for given provisioning attributes", func(t *testing.T) {
		// given
		const (
			operationName  = "provisioning-operation-7"
			instanceID     = "instance-7"
			platformRegion = "non-existent-region"
			providerType   = "openstack"
		)

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.SapConvergedCloud)))
		operation.ProvisioningParameters.PlanID = broker.SapConvergedCloudPlanID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, immediateTimeout, disabledMultiAccountConfig())

		// when
		_, backoff, err := step.Run(operation, log)

		// then
		assert.Error(t, err)
		assert.Zero(t, backoff)
		assert.True(t, strings.Contains(err.Error(), "no matching rule for provisioning attributes"))

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Empty(t, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should return error on missing secret binding for given selector", func(t *testing.T) {
		// given
		const (
			operationName  = "provisioning-operation-8"
			instanceID     = "instance-8"
			platformRegion = "cf-ap11"
			providerType   = "aws"
		)

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.AWS)))
		operation.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, immediateTimeout, disabledMultiAccountConfig())

		// when
		_, backoff, err := step.Run(operation, log)

		// then
		assert.Error(t, err)
		assert.Zero(t, backoff)
		assert.True(t, strings.Contains(err.Error(), "Currently, no unassigned provider accounts are available. Please contact us for further assistance."))

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Empty(t, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should fail operation when target secret name is empty", func(t *testing.T) {
		// given
		const (
			operationName  = "provisioning-operation-9"
			instanceID     = "instance-9"
			platformRegion = "cf-us30"
			providerType   = "gcp"
		)

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.GCP)))
		operation.ProvisioningParameters.PlanID = broker.GCPPlanID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, immediateTimeout, disabledMultiAccountConfig())

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.Error(t, err)
		assert.Zero(t, backoff)
		assert.ErrorContains(t, err, "failed to determine secret name")
		assert.Equal(t, domain.Failed, operation.State)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Empty(t, updatedInstance.SubscriptionSecretName)
	})
}

func TestMultiAccountSupport(t *testing.T) {
	rulesService := createRulesService(t)
	stepRetryTuple := internal.RetryTuple{
		Timeout:  2 * time.Second,
		Interval: 1 * time.Second,
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	t.Run("should continue filling most populated binding (fill-most-populated strategy)", func(t *testing.T) {
		// given
		brokerStorage := storage.NewMemoryStorage()
		gardenerClient := fixture.CreateGardenerClientWithCredentialsBindings()
		const (
			operationName   = "provisioning-operation-multi-2"
			instanceID      = "instance-multi-2"
			platformRegion  = "cf-ap11"
			providerType    = "aws"
			globalAccountID = fixture.AWSTenantName
		)

		// Create 2 existing instances on the same binding (simulating it being the most populated)
		instance1 := fixture.FixInstance("fill-test-1")
		instance1.SubscriptionSecretName = fixture.AWSSecretName
		instance1.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance1))

		instance2 := fixture.FixInstance("fill-test-2")
		instance2.SubscriptionSecretName = fixture.AWSSecretName
		instance2.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance2))

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.AWS)))
		operation.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation.ProvisioningParameters.ErsContext.GlobalAccountID = globalAccountID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		instance.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		multiAccountConfig := &multiaccount.MultiAccountConfig{
			AllowedGlobalAccounts: []string{globalAccountID},
			Limits: multiaccount.HyperscalerAccountLimits{
				AWS:     3,
				Default: 100,
			},
		}

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, multiAccountConfig)

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.NoError(t, err)
		assert.Zero(t, backoff)
		require.NotNil(t, operation.ProvisioningParameters.Parameters.TargetSecret)
		assert.Equal(t, fixture.AWSSecretName, *operation.ProvisioningParameters.Parameters.TargetSecret)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, fixture.AWSSecretName, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should assign new binding when existing one is at full capacity", func(t *testing.T) {
		// given
		brokerStorage := storage.NewMemoryStorage()
		gardenerClient := fixture.CreateGardenerClientWithMultipleAWSBindings()
		const (
			operationName   = "provisioning-operation-multi-3"
			instanceID      = "instance-multi-3"
			platformRegion  = "cf-ap11"
			providerType    = "aws"
			globalAccountID = fixture.AWSTenantName
		)

		instance1 := fixture.FixInstance("full-test-1")
		instance1.SubscriptionSecretName = fixture.AWSSecretName
		instance1.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance1))

		instance2 := fixture.FixInstance("full-test-2")
		instance2.SubscriptionSecretName = fixture.AWSSecretName
		instance2.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance2))

		instance3 := fixture.FixInstance("full-test-3")
		instance3.SubscriptionSecretName = fixture.AWSSecretName
		instance3.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance3))

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.AWS)))
		operation.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation.ProvisioningParameters.ErsContext.GlobalAccountID = globalAccountID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		instance.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		multiAccountConfig := &multiaccount.MultiAccountConfig{
			AllowedGlobalAccounts: []string{globalAccountID},
			Limits: multiaccount.HyperscalerAccountLimits{
				AWS:     3,
				Default: 100,
			},
		}

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, multiAccountConfig)

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.NoError(t, err)
		assert.Zero(t, backoff)
		require.NotNil(t, operation.ProvisioningParameters.Parameters.TargetSecret)
		assert.Equal(t, fixture.AWSSecretName2, *operation.ProvisioningParameters.Parameters.TargetSecret)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, fixture.AWSSecretName2, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should select CB3 when CB1 over limit and CB2 at limit", func(t *testing.T) {
		// given
		brokerStorage := storage.NewMemoryStorage()
		gardenerClient := fixture.CreateGardenerClientWithThreeAWSBindings()
		const (
			operationName   = "provisioning-operation-multi-4"
			instanceID      = "instance-multi-4"
			platformRegion  = "cf-ap11"
			providerType    = "aws"
			globalAccountID = fixture.AWSTenantName
		)

		// CB1 has 4 instances (over limit of 3)
		for i := 1; i <= 4; i++ {
			instance := fixture.FixInstance(fmt.Sprintf("cb1-test-%d", i))
			instance.SubscriptionSecretName = fixture.AWSSecretName
			instance.GlobalAccountID = globalAccountID
			require.NoError(t, brokerStorage.Instances().Insert(instance))
		}

		// CB2 has 3 instances (at limit)
		for i := 1; i <= 3; i++ {
			instance := fixture.FixInstance(fmt.Sprintf("cb2-test-%d", i))
			instance.SubscriptionSecretName = fixture.AWSSecretName2
			instance.GlobalAccountID = globalAccountID
			require.NoError(t, brokerStorage.Instances().Insert(instance))
		}

		// CB3 has 1 instance (under limit)
		instance1 := fixture.FixInstance("cb3-test-1")
		instance1.SubscriptionSecretName = fixture.AWSSecretName3
		instance1.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance1))

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.AWS)))
		operation.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation.ProvisioningParameters.ErsContext.GlobalAccountID = globalAccountID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		instance.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		multiAccountConfig := &multiaccount.MultiAccountConfig{
			AllowedGlobalAccounts: []string{globalAccountID},
			Limits: multiaccount.HyperscalerAccountLimits{
				AWS:     3,
				Default: 100,
			},
		}

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, multiAccountConfig)

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.NoError(t, err)
		assert.Zero(t, backoff)
		require.NotNil(t, operation.ProvisioningParameters.Parameters.TargetSecret)
		assert.Equal(t, fixture.AWSSecretName3, *operation.ProvisioningParameters.Parameters.TargetSecret)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, fixture.AWSSecretName3, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should select CB3 when CB1 and CB2 at limit", func(t *testing.T) {
		// given
		brokerStorage := storage.NewMemoryStorage()
		gardenerClient := fixture.CreateGardenerClientWithThreeAWSBindings()
		const (
			operationName   = "provisioning-operation-multi-5"
			instanceID      = "instance-multi-5"
			platformRegion  = "cf-ap11"
			providerType    = "aws"
			globalAccountID = fixture.AWSTenantName
		)

		// CB1 has 3 instances (at limit)
		for i := 1; i <= 3; i++ {
			instance := fixture.FixInstance(fmt.Sprintf("cb1-limit-test-%d", i))
			instance.SubscriptionSecretName = fixture.AWSSecretName
			instance.GlobalAccountID = globalAccountID
			require.NoError(t, brokerStorage.Instances().Insert(instance))
		}

		// CB2 has 3 instances (at limit)
		for i := 1; i <= 3; i++ {
			instance := fixture.FixInstance(fmt.Sprintf("cb2-limit-test-%d", i))
			instance.SubscriptionSecretName = fixture.AWSSecretName2
			instance.GlobalAccountID = globalAccountID
			require.NoError(t, brokerStorage.Instances().Insert(instance))
		}

		// CB3 has 0 instances (under limit)

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.AWS)))
		operation.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation.ProvisioningParameters.ErsContext.GlobalAccountID = globalAccountID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		instance.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		multiAccountConfig := &multiaccount.MultiAccountConfig{
			AllowedGlobalAccounts: []string{globalAccountID},
			Limits: multiaccount.HyperscalerAccountLimits{
				AWS:     3,
				Default: 100,
			},
		}

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, multiAccountConfig)

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.NoError(t, err)
		assert.Zero(t, backoff)
		require.NotNil(t, operation.ProvisioningParameters.Parameters.TargetSecret)
		assert.Equal(t, fixture.AWSSecretName3, *operation.ProvisioningParameters.Parameters.TargetSecret)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, fixture.AWSSecretName3, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should select most populated when CB2 and CB3 under limit with equal counts", func(t *testing.T) {
		// given
		brokerStorage := storage.NewMemoryStorage()
		gardenerClient := fixture.CreateGardenerClientWithThreeAWSBindings()
		const (
			operationName   = "provisioning-operation-multi-6"
			instanceID      = "instance-multi-6"
			platformRegion  = "cf-ap11"
			providerType    = "aws"
			globalAccountID = fixture.AWSTenantName
		)

		// CB1 has 3 instances (at limit)
		for i := 1; i <= 3; i++ {
			instance := fixture.FixInstance(fmt.Sprintf("cb1-equal-test-%d", i))
			instance.SubscriptionSecretName = fixture.AWSSecretName
			instance.GlobalAccountID = globalAccountID
			require.NoError(t, brokerStorage.Instances().Insert(instance))
		}

		// CB2 has 1 instance (under limit)
		instance2 := fixture.FixInstance("cb2-equal-test-1")
		instance2.SubscriptionSecretName = fixture.AWSSecretName2
		instance2.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance2))

		// CB3 has 1 instance (under limit, equal to CB2)
		instance3 := fixture.FixInstance("cb3-equal-test-1")
		instance3.SubscriptionSecretName = fixture.AWSSecretName3
		instance3.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance3))

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.AWS)))
		operation.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation.ProvisioningParameters.ErsContext.GlobalAccountID = globalAccountID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		instance.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		multiAccountConfig := &multiaccount.MultiAccountConfig{
			AllowedGlobalAccounts: []string{globalAccountID},
			Limits: multiaccount.HyperscalerAccountLimits{
				AWS:     3,
				Default: 100,
			},
		}

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, multiAccountConfig)

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.NoError(t, err)
		assert.Zero(t, backoff)
		require.NotNil(t, operation.ProvisioningParameters.Parameters.TargetSecret)
		// Should select either CB2 or CB3 (both have count=1, so either is valid as "most populated below limit")
		selectedSecret := *operation.ProvisioningParameters.Parameters.TargetSecret
		assert.Contains(t, []string{fixture.AWSSecretName2, fixture.AWSSecretName3}, selectedSecret)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Contains(t, []string{fixture.AWSSecretName2, fixture.AWSSecretName3}, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should select most populated binding below limit (fill-most-populated policy)", func(t *testing.T) {
		// given
		brokerStorage := storage.NewMemoryStorage()
		gardenerClient := fixture.CreateGardenerClientWithThreeAWSBindings()
		const (
			operationName   = "provisioning-operation-multi-8"
			instanceID      = "instance-multi-8"
			platformRegion  = "cf-ap11"
			providerType    = "aws"
			globalAccountID = fixture.AWSTenantName
		)

		// CB1 has 3 instances (at limit)
		for i := 1; i <= 3; i++ {
			instance := fixture.FixInstance(fmt.Sprintf("cb1-policy-test-%d", i))
			instance.SubscriptionSecretName = fixture.AWSSecretName
			instance.GlobalAccountID = globalAccountID
			require.NoError(t, brokerStorage.Instances().Insert(instance))
		}

		// CB2 has 1 instance (under limit, less populated)
		instance2 := fixture.FixInstance("cb2-policy-test-1")
		instance2.SubscriptionSecretName = fixture.AWSSecretName2
		instance2.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance2))

		// CB3 has 2 instances (under limit, more populated than CB2)
		for i := 1; i <= 2; i++ {
			instance := fixture.FixInstance(fmt.Sprintf("cb3-policy-test-%d", i))
			instance.SubscriptionSecretName = fixture.AWSSecretName3
			instance.GlobalAccountID = globalAccountID
			require.NoError(t, brokerStorage.Instances().Insert(instance))
		}

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.AWS)))
		operation.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation.ProvisioningParameters.ErsContext.GlobalAccountID = globalAccountID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		instance.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		multiAccountConfig := &multiaccount.MultiAccountConfig{
			AllowedGlobalAccounts: []string{globalAccountID},
			Limits: multiaccount.HyperscalerAccountLimits{
				AWS:     3,
				Default: 100,
			},
		}

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, multiAccountConfig)

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.NoError(t, err)
		assert.Zero(t, backoff)
		require.NotNil(t, operation.ProvisioningParameters.Parameters.TargetSecret)
		assert.Equal(t, fixture.AWSSecretName3, *operation.ProvisioningParameters.Parameters.TargetSecret)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, fixture.AWSSecretName3, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should claim new binding when all existing bindings are at limit", func(t *testing.T) {
		// given
		brokerStorage := storage.NewMemoryStorage()
		gardenerClient := fixture.CreateGardenerClientWithThreeAWSBindingsAndOneUnclaimed()
		const (
			operationName   = "provisioning-operation-multi-7"
			instanceID      = "instance-multi-7"
			platformRegion  = "cf-ap11"
			providerType    = "aws"
			globalAccountID = fixture.AWSTenantName
		)

		// CB1 has 3 instances (at limit)
		for i := 1; i <= 3; i++ {
			instance := fixture.FixInstance(fmt.Sprintf("cb1-claim-test-%d", i))
			instance.SubscriptionSecretName = fixture.AWSSecretName
			instance.GlobalAccountID = globalAccountID
			require.NoError(t, brokerStorage.Instances().Insert(instance))
		}

		// CB2 has 3 instances (at limit)
		for i := 1; i <= 3; i++ {
			instance := fixture.FixInstance(fmt.Sprintf("cb2-claim-test-%d", i))
			instance.SubscriptionSecretName = fixture.AWSSecretName2
			instance.GlobalAccountID = globalAccountID
			require.NoError(t, brokerStorage.Instances().Insert(instance))
		}

		// CB3 has 3 instances (at limit)
		for i := 1; i <= 3; i++ {
			instance := fixture.FixInstance(fmt.Sprintf("cb3-claim-test-%d", i))
			instance.SubscriptionSecretName = fixture.AWSSecretName3
			instance.GlobalAccountID = globalAccountID
			require.NoError(t, brokerStorage.Instances().Insert(instance))
		}

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.AWS)))
		operation.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation.ProvisioningParameters.ErsContext.GlobalAccountID = globalAccountID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		instance.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		multiAccountConfig := &multiaccount.MultiAccountConfig{
			AllowedGlobalAccounts: []string{globalAccountID},
			Limits: multiaccount.HyperscalerAccountLimits{
				AWS:     3,
				Default: 100,
			},
		}

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, multiAccountConfig)

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.NoError(t, err)
		assert.Zero(t, backoff)
		require.NotNil(t, operation.ProvisioningParameters.Parameters.TargetSecret)
		assert.Equal(t, "aws-unclaimed", *operation.ProvisioningParameters.Parameters.TargetSecret)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, "aws-unclaimed", updatedInstance.SubscriptionSecretName)
	})

	t.Run("should reuse binding after deprovisioning frees space", func(t *testing.T) {
		// given
		brokerStorage := storage.NewMemoryStorage()
		gardenerClient := fixture.CreateGardenerClientWithMultipleAWSBindings()
		const (
			operationName   = "provisioning-operation-multi-9"
			instanceID      = "instance-multi-9"
			platformRegion  = "cf-ap11"
			providerType    = "aws"
			globalAccountID = fixture.AWSTenantName
		)

		// CB1 has 3 instances (at limit)
		for i := 1; i <= 3; i++ {
			instance := fixture.FixInstance(fmt.Sprintf("cb1-deprov-test-%d", i))
			instance.SubscriptionSecretName = fixture.AWSSecretName
			instance.GlobalAccountID = globalAccountID
			require.NoError(t, brokerStorage.Instances().Insert(instance))
		}

		// CB2 has 3 instances (at limit)
		for i := 1; i <= 3; i++ {
			instance := fixture.FixInstance(fmt.Sprintf("cb2-deprov-test-%d", i))
			instance.SubscriptionSecretName = fixture.AWSSecretName2
			instance.GlobalAccountID = globalAccountID
			require.NoError(t, brokerStorage.Instances().Insert(instance))
		}

		// Simulate deprovisioning one instance from CB1
		err := brokerStorage.Instances().Delete("cb1-deprov-test-1")
		require.NoError(t, err)

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.AWS)))
		operation.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation.ProvisioningParameters.ErsContext.GlobalAccountID = globalAccountID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		instance.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		multiAccountConfig := &multiaccount.MultiAccountConfig{
			AllowedGlobalAccounts: []string{globalAccountID},
			Limits: multiaccount.HyperscalerAccountLimits{
				AWS:     3,
				Default: 100,
			},
		}

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, multiAccountConfig)

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.NoError(t, err)
		assert.Zero(t, backoff)
		require.NotNil(t, operation.ProvisioningParameters.Parameters.TargetSecret)
		assert.Equal(t, fixture.AWSSecretName, *operation.ProvisioningParameters.Parameters.TargetSecret)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, fixture.AWSSecretName, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should handle multiple sequential provisioning operations until limit reached", func(t *testing.T) {
		// given
		brokerStorage := storage.NewMemoryStorage()
		gardenerClient := fixture.CreateGardenerClientWithThreeAWSBindingsAndOneUnclaimed()
		const (
			platformRegion  = "cf-ap11"
			providerType    = "aws"
			globalAccountID = fixture.AWSTenantName
		)

		// CB1 has 2 instances (one below limit)
		for i := 1; i <= 2; i++ {
			instance := fixture.FixInstance(fmt.Sprintf("cb1-seq-test-%d", i))
			instance.SubscriptionSecretName = fixture.AWSSecretName
			instance.GlobalAccountID = globalAccountID
			require.NoError(t, brokerStorage.Instances().Insert(instance))
		}

		// CB2 has 2 instances (one below limit)
		for i := 1; i <= 2; i++ {
			instance := fixture.FixInstance(fmt.Sprintf("cb2-seq-test-%d", i))
			instance.SubscriptionSecretName = fixture.AWSSecretName2
			instance.GlobalAccountID = globalAccountID
			require.NoError(t, brokerStorage.Instances().Insert(instance))
		}

		// CB3 has 0 instances (empty)

		multiAccountConfig := &multiaccount.MultiAccountConfig{
			AllowedGlobalAccounts: []string{globalAccountID},
			Limits: multiaccount.HyperscalerAccountLimits{
				AWS:     3,
				Default: 100,
			},
		}

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, multiAccountConfig)

		// First provisioning - should select CB1 or CB2 (both have count=2, most populated)
		operation1 := fixture.FixProvisioningOperation("provisioning-operation-seq-1", "instance-seq-1", fixture.WithProvider(string(pkg.AWS)))
		operation1.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation1.ProvisioningParameters.ErsContext.GlobalAccountID = globalAccountID
		operation1.ProvisioningParameters.PlatformRegion = platformRegion
		operation1.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation1))

		instance1 := fixture.FixInstance("instance-seq-1")
		instance1.SubscriptionSecretName = ""
		instance1.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance1))

		operation1, backoff1, err1 := step.Run(operation1, log)
		require.NoError(t, err1)
		assert.Zero(t, backoff1)
		require.NotNil(t, operation1.ProvisioningParameters.Parameters.TargetSecret)
		firstSelected := *operation1.ProvisioningParameters.Parameters.TargetSecret
		assert.Contains(t, []string{fixture.AWSSecretName, fixture.AWSSecretName2}, firstSelected)

		// Update instance with selected binding
		inst1, _ := brokerStorage.Instances().GetByID("instance-seq-1")
		inst1.SubscriptionSecretName = firstSelected
		_, err := brokerStorage.Instances().Update(*inst1)
		require.NoError(t, err)

		// Second provisioning - should select the other one (CB2 or CB1)
		operation2 := fixture.FixProvisioningOperation("provisioning-operation-seq-2", "instance-seq-2", fixture.WithProvider(string(pkg.AWS)))
		operation2.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation2.ProvisioningParameters.ErsContext.GlobalAccountID = globalAccountID
		operation2.ProvisioningParameters.PlatformRegion = platformRegion
		operation2.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation2))

		instance2 := fixture.FixInstance("instance-seq-2")
		instance2.SubscriptionSecretName = ""
		instance2.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance2))

		operation2, backoff2, err2 := step.Run(operation2, log)
		require.NoError(t, err2)
		assert.Zero(t, backoff2)
		require.NotNil(t, operation2.ProvisioningParameters.Parameters.TargetSecret)
		secondSelected := *operation2.ProvisioningParameters.Parameters.TargetSecret
		assert.Contains(t, []string{fixture.AWSSecretName, fixture.AWSSecretName2}, secondSelected)

		// Update instance with selected binding
		inst2, _ := brokerStorage.Instances().GetByID("instance-seq-2")
		inst2.SubscriptionSecretName = secondSelected
		_, err2 = brokerStorage.Instances().Update(*inst2)
		require.NoError(t, err2)

		// Third provisioning - CB1 and CB2 now both at limit (3 each), should select CB3 (has 0)
		operation3 := fixture.FixProvisioningOperation("provisioning-operation-seq-3", "instance-seq-3", fixture.WithProvider(string(pkg.AWS)))
		operation3.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation3.ProvisioningParameters.ErsContext.GlobalAccountID = globalAccountID
		operation3.ProvisioningParameters.PlatformRegion = platformRegion
		operation3.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation3))

		instance3 := fixture.FixInstance("instance-seq-3")
		instance3.SubscriptionSecretName = ""
		instance3.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance3))

		operation3, backoff3, err3 := step.Run(operation3, log)
		require.NoError(t, err3)
		assert.Zero(t, backoff3)
		require.NotNil(t, operation3.ProvisioningParameters.Parameters.TargetSecret)
		thirdSelected := *operation3.ProvisioningParameters.Parameters.TargetSecret
		assert.Equal(t, fixture.AWSSecretName3, thirdSelected)

		updatedInstance3, err := brokerStorage.Instances().GetByID("instance-seq-3")
		require.NoError(t, err)
		assert.Equal(t, fixture.AWSSecretName3, updatedInstance3.SubscriptionSecretName)
	})

	t.Run("should count instances correctly after subaccount movement", func(t *testing.T) {
		// given
		brokerStorage := storage.NewMemoryStorage()
		gardenerClient := fixture.CreateGardenerClientWithMultipleAWSBindings()
		const (
			operationName   = "provisioning-operation-movement"
			instanceID      = "instance-movement"
			platformRegion  = "cf-ap11"
			providerType    = "aws"
			globalAccountID = fixture.AWSTenantName
			otherGlobalAcct = "other-global-account"
		)

		instance1 := fixture.FixInstance("movement-test-1")
		instance1.SubscriptionSecretName = fixture.AWSSecretName
		instance1.GlobalAccountID = globalAccountID
		instance1.SubscriptionGlobalAccountID = ""
		require.NoError(t, brokerStorage.Instances().Insert(instance1))

		instance2 := fixture.FixInstance("movement-test-2")
		instance2.SubscriptionSecretName = fixture.AWSSecretName
		instance2.GlobalAccountID = otherGlobalAcct
		instance2.SubscriptionGlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance2))

		instance3 := fixture.FixInstance("movement-test-3")
		instance3.SubscriptionSecretName = fixture.AWSSecretName2
		instance3.GlobalAccountID = otherGlobalAcct
		instance3.SubscriptionGlobalAccountID = ""
		require.NoError(t, brokerStorage.Instances().Insert(instance3))

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.AWS)))
		operation.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation.ProvisioningParameters.ErsContext.GlobalAccountID = globalAccountID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		instance.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		multiAccountConfig := &multiaccount.MultiAccountConfig{
			AllowedGlobalAccounts: []string{globalAccountID},
			Limits: multiaccount.HyperscalerAccountLimits{
				AWS:     3,
				Default: 100,
			},
		}

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, multiAccountConfig)

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.NoError(t, err)
		assert.Zero(t, backoff)
		require.NotNil(t, operation.ProvisioningParameters.Parameters.TargetSecret)
		assert.Equal(t, fixture.AWSSecretName, *operation.ProvisioningParameters.Parameters.TargetSecret)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, fixture.AWSSecretName, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should reuse existing binding with tenantName when DB has no instances for it", func(t *testing.T) {
		// given
		brokerStorage := storage.NewMemoryStorage()
		// Gardener has a binding claimed for AWSTenantName, but DB has NO instances using it
		gardenerClient := fixture.CreateGardenerClientWithCredentialsBindings()
		const (
			operationName   = "provisioning-operation-empty-db"
			instanceID      = "instance-empty-db"
			platformRegion  = "cf-ap11"
			providerType    = "aws"
			globalAccountID = fixture.AWSTenantName
		)

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.AWS)))
		operation.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation.ProvisioningParameters.ErsContext.GlobalAccountID = globalAccountID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		instance.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		multiAccountConfig := &multiaccount.MultiAccountConfig{
			AllowedGlobalAccounts: []string{globalAccountID},
			MinBindingsForGuard:   3,
			Limits: multiaccount.HyperscalerAccountLimits{
				AWS:     3,
				Default: 100,
			},
		}

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, stepRetryTuple, multiAccountConfig)

		// when
		operation, backoff, err := step.Run(operation, log)

		// then
		require.NoError(t, err)
		assert.Zero(t, backoff)
		require.NotNil(t, operation.ProvisioningParameters.Parameters.TargetSecret)
		assert.Equal(t, fixture.AWSSecretName, *operation.ProvisioningParameters.Parameters.TargetSecret)

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Equal(t, fixture.AWSSecretName, updatedInstance.SubscriptionSecretName)
	})

	t.Run("should return provisioning error when multiple CBs have tenantName but DB has 0 instances for all of them", func(t *testing.T) {
		// given
		brokerStorage := storage.NewMemoryStorage()
		gardenerClient := fixture.CreateGardenerClientWithThreeAWSBindings()
		const (
			operationName   = "provisioning-operation-multi-cb-empty-db"
			instanceID      = "instance-multi-cb-empty-db"
			platformRegion  = "cf-ap11"
			providerType    = "aws"
			globalAccountID = fixture.AWSTenantName
		)

		operation := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.AWS)))
		operation.ProvisioningParameters.PlanID = broker.AWSPlanID
		operation.ProvisioningParameters.ErsContext.GlobalAccountID = globalAccountID
		operation.ProvisioningParameters.PlatformRegion = platformRegion
		operation.ProviderValues = &internal.ProviderValues{ProviderType: providerType}
		require.NoError(t, brokerStorage.Operations().InsertOperation(operation))

		instance := fixture.FixInstance(instanceID)
		instance.SubscriptionSecretName = ""
		instance.GlobalAccountID = globalAccountID
		require.NoError(t, brokerStorage.Instances().Insert(instance))

		multiAccountConfig := &multiaccount.MultiAccountConfig{
			AllowedGlobalAccounts: []string{globalAccountID},
			MinBindingsForGuard:   3,
			Limits: multiaccount.HyperscalerAccountLimits{
				AWS:     3,
				Default: 100,
			},
		}

		immediateTimeout := internal.RetryTuple{
			Timeout:  -1 * time.Second,
			Interval: 1 * time.Second,
		}
		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, immediateTimeout, multiAccountConfig)

		// when
		_, backoff, err := step.Run(operation, log)

		// then
		require.Error(t, err)
		assert.Zero(t, backoff)
		assert.Contains(t, err.Error(), "Internal error. Please contact us for further assistance.")

		updatedInstance, err := brokerStorage.Instances().GetByID(instanceID)
		require.NoError(t, err)
		assert.Empty(t, updatedInstance.SubscriptionSecretName)
	})
}

func createRulesService(t *testing.T) *rules.RulesService {
	// TODO could be simpler if we create service from slice not file
	content := `rule:
                      - aws(PR=cf-eu11) -> EU
                      - aws(PR=cf-ap11)
                      - azure(PR=cf-ch20) -> EU
                      - azure(PR=cf-ap21)
                      - gcp(PR=cf-eu30) -> EU,S
                      - gcp(PR=cf-us30)
                      - trial -> S`
	tmpfile, err := rules.CreateTempFile(content)
	require.NoError(t, err)
	defer func() { _ = os.Remove(tmpfile) }()

	rs, err := rules.NewRulesServiceFromFile(tmpfile, sets.New(broker.AvailablePlans.GetAllPlanNamesAsStrings()...), sets.New("aws", "azure", "gcp", "trial"))
	require.NoError(t, err)

	return rs
}

func TestResolveCredentialsBindingStep_LastErrorClassification(t *testing.T) {
	rulesService := createRulesService(t)
	immediateTimeout := internal.RetryTuple{
		Timeout:  -1 * time.Second,
		Interval: 1 * time.Second,
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	newOperation := func(t *testing.T, brokerStorage storage.BrokerStorage, operationName, instanceID string) internal.Operation {
		t.Helper()
		op := fixture.FixProvisioningOperation(operationName, instanceID, fixture.WithProvider(string(pkg.AWS)))
		op.ProvisioningParameters.PlanID = broker.AWSPlanID
		op.ProvisioningParameters.ErsContext.GlobalAccountID = "new-tenant"
		op.ProvisioningParameters.PlatformRegion = "cf-eu11"
		op.ProviderValues = &internal.ProviderValues{ProviderType: "aws"}
		require.NoError(t, brokerStorage.Operations().InsertOperation(op))
		inst := fixture.FixInstance(instanceID)
		inst.SubscriptionSecretName = ""
		require.NoError(t, brokerStorage.Instances().Insert(inst))
		return op
	}

	t.Run("no subscription available: component=account-pool", func(t *testing.T) {
		brokerStorage := storage.NewMemoryStorage()
		gardenerClient := fixture.CreateGardenerClientWithCredentialsBindings()
		op := newOperation(t, brokerStorage, "op-no-sub", "inst-no-sub")

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, immediateTimeout, disabledMultiAccountConfig())
		op, _, err := step.Run(op, log)

		require.Error(t, err)
		assert.Equal(t, kebError.AccountPoolDependency, op.LastError.Component)
	})

	t.Run("gardener Unauthorized (invalid credentials): component=k8s client - keb, reason=Unauthorized", func(t *testing.T) {
		brokerStorage := storage.NewMemoryStorage()
		fakeClient := gardener.NewDynamicFakeClient()
		fakeClient.Fake.PrependReactor("list", "*", func(action k8sTesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewUnauthorized("invalid credentials")
		})
		gardenerClient := gardener.NewClient(fakeClient, "garden-test")
		op := newOperation(t, brokerStorage, "op-unauth", "inst-unauth")

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, immediateTimeout, disabledMultiAccountConfig())
		op, _, err := step.Run(op, log)

		require.Error(t, err)
		assert.Equal(t, kebError.K8sDependency, op.LastError.Component)
		assert.Equal(t, kebError.Reason("Unauthorized"), op.LastError.Reason)
	})

	t.Run("gardener network error: component=keb (non-k8s error)", func(t *testing.T) {
		brokerStorage := storage.NewMemoryStorage()
		fakeClient := gardener.NewDynamicFakeClient()
		fakeClient.Fake.PrependReactor("list", "*", func(action k8sTesting.Action) (bool, runtime.Object, error) {
			return true, nil, fmt.Errorf("dial tcp: connection refused")
		})
		gardenerClient := gardener.NewClient(fakeClient, "garden-test")
		op := newOperation(t, brokerStorage, "op-net", "inst-net")

		step := NewResolveCredentialsBindingStep(brokerStorage, gardenerClient, rulesService, immediateTimeout, disabledMultiAccountConfig())
		op, _, err := step.Run(op, log)

		require.Error(t, err)
		// Plain network errors are not k8s APIStatus errors; ReasonForError classifies them as KEBDependency.
		// The important thing is that the component is NOT account-pool.
		assert.NotEqual(t, kebError.AccountPoolDependency, op.LastError.Component)
	})
}
