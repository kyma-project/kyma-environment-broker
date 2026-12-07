package update

import (
	"context"
	"log/slog"
	"time"

	pkg "github.com/kyma-project/kyma-environment-broker/common/runtime"
	btpmanagercredentials "github.com/kyma-project/kyma-environment-broker/internal/btpmanager/credentials"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/kyma-project/kyma-environment-broker/internal"
	kebError "github.com/kyma-project/kyma-environment-broker/internal/error"
	"github.com/kyma-project/kyma-environment-broker/internal/process"
	"github.com/kyma-project/kyma-environment-broker/internal/storage"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	updateBTPRetryInterval = 5 * time.Second
	updateBTPRetryTimeout  = 2 * time.Minute
)

type SyncBTPOperatorCredentialsStep struct {
	operationManager  *process.OperationManager
	k8sClientProvider btpmanagercredentials.K8sClientProvider
	actions           storage.Actions
}

func NewSyncBTPOperatorCredentialsStep(db storage.BrokerStorage, k8sClientProvider btpmanagercredentials.K8sClientProvider) *SyncBTPOperatorCredentialsStep {
	step := &SyncBTPOperatorCredentialsStep{
		k8sClientProvider: k8sClientProvider,
		actions:           db.Actions(),
	}
	step.operationManager = process.NewOperationManager(db.Operations(), step.Name(), kebError.BtpManagerDependency)
	return step
}

func (s *SyncBTPOperatorCredentialsStep) Name() string {
	return "Sync_BTP_Operator_Credentials"
}

func (s *SyncBTPOperatorCredentialsStep) Run(operation internal.Operation, log *slog.Logger) (internal.Operation, time.Duration, error) {
	clusterID := operation.InstanceDetails.ServiceManagerClusterID
	if clusterID == "" {
		// The cluster ID is generated during provisioning only when the instance was provisioned
		// with SM credentials. An empty cluster ID here means the instance had no credentials at
		// provisioning, so KEB does not start managing the sap-btp-manager secret on update.
		log.Info("no cluster ID on the instance — instance was provisioned without SM credentials, skipping secret sync", "runtimeID", operation.RuntimeID)
		return s.silentOutcome(operation, "sap-btp-manager Secret not updated: instance was provisioned without SM credentials", log)
	}

	log.Info("syncing sap-btp-manager secret", "runtimeID", operation.RuntimeID, "clusterID", clusterID)

	k8sClient, err := s.k8sClientProvider.K8sClientForRuntimeID(operation.RuntimeID)
	if err != nil {
		log.Error("kubernetes client not available", "runtimeID", operation.RuntimeID, "error", err)
		return s.operationManager.RetryOperation(operation, "unable to get K8S client", err, updateBTPRetryInterval, updateBTPRetryTimeout, log)
	}

	current := &corev1.Secret{}
	getErr := k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		Name:      btpmanagercredentials.BtpManagerSecretName,
	}, current)

	if getErr != nil && !k8serrors.IsNotFound(getErr) {
		log.Warn("failed to get sap-btp-manager secret, will retry", "error", getErr)
		return s.operationManager.RetryOperation(operation, "failed to get sap-btp-manager secret", getErr, updateBTPRetryInterval, updateBTPRetryTimeout, log)
	}

	creds := operation.ProvisioningParameters.ErsContext.SMOperatorCredentials
	desired, credsErr := btpmanagercredentials.PrepareSecret(creds, clusterID)

	if credsErr != nil {
		if getErr == nil {
			// Existing secret on the cluster is still valid — skip rather than fail permanently.
			log.Info("credentials are incomplete but existing secret is present — skipping write", "runtimeID", operation.RuntimeID, "error", credsErr)
			return s.recordedOutcome(operation, "sap-btp-manager Secret not updated: incomplete credentials but existing secret preserved", log)
		}
		log.Error("credentials are incomplete and no existing secret to fall back on", "error", credsErr)
		return s.operationManager.OperationFailed(operation, "credentials are incomplete", credsErr, log)
	}

	if getErr == nil && current.Labels[btpmanagercredentials.SkipReconciliationLabel] == "true" {
		switch {
		case btpmanagercredentials.SecretStableFieldsMatch(current, creds) && btpmanagercredentials.SecretClusterIDMatches(current, clusterID):
			// clientid and tokenurl match and cluster_id is the expected one — label was set only for credential rotation; remove it; only default labels will remain, if user added some labels it will be deleted
			log.Info("sap-btp-manager secret has skip-reconciliation label but stable fields match — removing label and syncing credentials", "runtimeID", operation.RuntimeID)
			if err := btpmanagercredentials.CreateOrUpdateSecret(k8sClient, desired, log); err != nil {
				log.Warn("failed to write sap-btp-manager secret, will retry", "runtimeID", operation.RuntimeID, "error", err)
				return s.operationManager.RetryOperation(operation, "failed to write sap-btp-manager secret", err, updateBTPRetryInterval, updateBTPRetryTimeout, log)
			}
			return s.recordedOutcome(operation, "sap-btp-manager Secret updated with new credentials, skip-reconciliation label removed", log)
		case btpmanagercredentials.SecretStableFieldsMatch(current, creds):
			// clientid and tokenurl match but cluster_id differs (unexpected, out-of-band change) —
			// rotate the credentials but keep the existing cluster_id and the skip-reconciliation label
			log.Info("sap-btp-manager secret has skip-reconciliation label and stable fields match but cluster_id differs — syncing credentials, keeping cluster_id and label", "runtimeID", operation.RuntimeID)
			if err := btpmanagercredentials.UpdateSecretCredentialsPreservingClusterIDAndLabels(k8sClient, current, creds, log); err != nil {
				log.Warn("failed to write sap-btp-manager secret, will retry", "runtimeID", operation.RuntimeID, "error", err)
				return s.operationManager.RetryOperation(operation, "failed to write sap-btp-manager secret", err, updateBTPRetryInterval, updateBTPRetryTimeout, log)
			}
			return s.recordedOutcome(operation, "sap-btp-manager Secret credentials updated, cluster ID and skip-reconciliation label preserved", log)
		default:
			// stable fields differ — user intentionally manages this secret; leave it untouched
			log.Info("sap-btp-manager secret has skip-reconciliation label and stable fields differ — leaving secret untouched, skipping", "runtimeID", operation.RuntimeID)
			return s.recordedOutcome(operation, "sap-btp-manager Secret not updated: skip-reconciliation label present and stable fields differ — user manages this secret", log)
		}
	}

	if getErr == nil && btpmanagercredentials.SecretSatisfiesDesired(current, desired) {
		log.Info("sap-btp-manager secret already up to date — skipping write", "runtimeID", operation.RuntimeID)
		// no cluster-side change happened, so do not record an audit action
		return s.silentOutcome(operation, "sap-btp-manager Secret already up to date — no write needed", log)
	}

	// when we reach this point, either the secret does not exist or it does not satisfy the desired state
	log.Info("writing sap-btp-manager secret to SKR cluster", "runtimeID", operation.RuntimeID, "secretExists", getErr == nil)
	if err := btpmanagercredentials.CreateOrUpdateSecret(k8sClient, desired, log); err != nil {
		log.Warn("failed to write sap-btp-manager secret, will retry", "runtimeID", operation.RuntimeID, "error", err)
		return s.operationManager.RetryOperation(operation, "failed to write sap-btp-manager secret", err, updateBTPRetryInterval, updateBTPRetryTimeout, log)
	}

	log.Info("sap-btp-manager secret synced successfully", "runtimeID", operation.RuntimeID)
	return s.recordedOutcome(operation, "sap-btp-manager Secret updated with new credentials", log)
}

// recordedOutcome persists the outcome description on the operation and, once the description is
// persisted successfully, records a best-effort BTP secret sync audit action. Used for outcomes
// that changed the Secret in the SKR cluster or deliberately skipped a user-managed Secret.
func (s *SyncBTPOperatorCredentialsStep) recordedOutcome(operation internal.Operation, description string, log *slog.Logger) (internal.Operation, time.Duration, error) {
	updated, backoff, err := s.persistDescription(operation, description, log)
	if err == nil {
		s.recordSyncAction(operation.InstanceID, description, log)
	}
	return updated, backoff, err
}

// silentOutcome persists the outcome description without recording an audit action. Used for no-op
// outcomes where nothing changed in the SKR cluster.
func (s *SyncBTPOperatorCredentialsStep) silentOutcome(operation internal.Operation, description string, log *slog.Logger) (internal.Operation, time.Duration, error) {
	return s.persistDescription(operation, description, log)
}

// persistDescription writes the outcome description onto the operation. On a persist error it logs
// and returns the error together with the retry backoff so the step is retried.
func (s *SyncBTPOperatorCredentialsStep) persistDescription(operation internal.Operation, description string, log *slog.Logger) (internal.Operation, time.Duration, error) {
	updated, backoff, err := s.operationManager.UpdateOperation(operation, func(op *internal.Operation) {
		op.Description = description
	}, log)
	if err != nil {
		log.Error("failed to persist operation description", "error", err)
	}
	return updated, backoff, err
}

// recordSyncAction inserts a best-effort BTP secret sync audit action. A failure to insert is
// logged but never fails the operation.
func (s *SyncBTPOperatorCredentialsStep) recordSyncAction(instanceID, message string, log *slog.Logger) {
	if err := s.actions.InsertAction(pkg.BTPSecretSyncActionType, instanceID, message, "", ""); err != nil {
		log.Error("failed to insert BTP secret sync action", "instanceID", instanceID, "error", err)
	}
}
