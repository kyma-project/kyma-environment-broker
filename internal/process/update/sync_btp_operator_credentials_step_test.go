package update

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	btpmanagercredentials "github.com/kyma-project/kyma-environment-broker/internal/btpmanager/credentials"
	"github.com/kyma-project/kyma-environment-broker/internal/kubeconfig"
	"github.com/pivotal-cf/brokerapi/v12/domain"

	pkg "github.com/kyma-project/kyma-environment-broker/common/runtime"
	"github.com/kyma-project/kyma-environment-broker/internal"
	"github.com/kyma-project/kyma-environment-broker/internal/fixture"
	"github.com/kyma-project/kyma-environment-broker/internal/storage"
	apicorev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncBTPOperatorCredentialsStep_SecretAbsent(t *testing.T) {
	// given
	memoryStorage := storage.NewMemoryStorage()
	scheme := internal.NewSchemeForTests(t)
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	operation := fixUpdateOperationWithClusterIDAndCredentials()
	require.NoError(t, memoryStorage.Operations().InsertOperation(operation))
	step := NewSyncBTPOperatorCredentialsStep(memoryStorage, kubeconfig.NewFakeK8sClientProvider(k8sClient))

	// when
	result, backoff, err := step.Run(operation, fixUpdateLogger())

	// then
	require.NoError(t, err)
	assert.Zero(t, backoff)
	assertUpdateSecretContent(t, k8sClient, operation.ProvisioningParameters.ErsContext.SMOperatorCredentials, operation.InstanceDetails.ServiceManagerClusterID)
	assert.Equal(t, "sap-btp-manager Secret updated with new credentials", result.Description)
}

func TestSyncBTPOperatorCredentialsStep_SecretMatchingNoWrite(t *testing.T) {
	// given
	memoryStorage := storage.NewMemoryStorage()
	scheme := internal.NewSchemeForTests(t)
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	operation := fixUpdateOperationWithClusterIDAndCredentials()
	require.NoError(t, memoryStorage.Operations().InsertOperation(operation))
	step := NewSyncBTPOperatorCredentialsStep(memoryStorage, kubeconfig.NewFakeK8sClientProvider(k8sClient))

	// first run creates the secret
	_, _, err := step.Run(operation, fixUpdateLogger())
	require.NoError(t, err)

	// capture ResourceVersion after first write
	secret := &apicorev1.Secret{}
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		Name:      btpmanagercredentials.BtpManagerSecretName,
	}, secret))
	rvBefore := secret.ResourceVersion

	// when — run again with same credentials
	result, backoff, err := step.Run(operation, fixUpdateLogger())

	// then — no write, ResourceVersion unchanged, description set
	require.NoError(t, err)
	assert.Zero(t, backoff)
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		Name:      btpmanagercredentials.BtpManagerSecretName,
	}, secret))
	assert.Equal(t, rvBefore, secret.ResourceVersion)
	assert.Equal(t, "sap-btp-manager Secret already up to date — no write needed", result.Description)
}

func TestSyncBTPOperatorCredentialsStep_SecretUpdatedOnRotation(t *testing.T) {
	// given
	memoryStorage := storage.NewMemoryStorage()
	scheme := internal.NewSchemeForTests(t)
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	operation := fixUpdateOperationWithClusterIDAndCredentials()
	require.NoError(t, memoryStorage.Operations().InsertOperation(operation))
	step := NewSyncBTPOperatorCredentialsStep(memoryStorage, kubeconfig.NewFakeK8sClientProvider(k8sClient))

	// first run creates the secret
	_, _, err := step.Run(operation, fixUpdateLogger())
	require.NoError(t, err)

	// when — credentials are rotated
	operation.ProvisioningParameters.ErsContext.SMOperatorCredentials.ClientSecret = "rotated-secret"
	result, backoff, err := step.Run(operation, fixUpdateLogger())

	// then — secret updated with new value, description set
	require.NoError(t, err)
	assert.Zero(t, backoff)
	assertUpdateSecretContent(t, k8sClient, operation.ProvisioningParameters.ErsContext.SMOperatorCredentials, operation.InstanceDetails.ServiceManagerClusterID)
	assert.Equal(t, "sap-btp-manager Secret updated with new credentials", result.Description)
}

func TestSyncBTPOperatorCredentialsStep_EmptyClusterIDSkipsWrite(t *testing.T) {
	// given — no cluster ID means the instance was provisioned without SM credentials
	memoryStorage := storage.NewMemoryStorage()
	scheme := internal.NewSchemeForTests(t)
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	operation := fixUpdateOperationWithClusterIDAndCredentials()
	operation.InstanceDetails.ServiceManagerClusterID = ""
	require.NoError(t, memoryStorage.Operations().InsertOperation(operation))
	step := NewSyncBTPOperatorCredentialsStep(memoryStorage, kubeconfig.NewFakeK8sClientProvider(k8sClient))

	// when
	result, backoff, err := step.Run(operation, fixUpdateLogger())

	// then — no secret written, operation succeeds with a skip description
	require.NoError(t, err)
	assert.Zero(t, backoff)
	assert.Contains(t, result.Description, "provisioned without SM credentials")
	secret := &apicorev1.Secret{}
	getErr := k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		Name:      btpmanagercredentials.BtpManagerSecretName,
	}, secret)
	assert.True(t, apierrors.IsNotFound(getErr), "no secret must be created when the instance has no cluster ID")
}

func TestSyncBTPOperatorCredentialsStep_SKRClientUnavailableRetries(t *testing.T) {
	// given
	memoryStorage := storage.NewMemoryStorage()
	operation := fixUpdateOperationWithClusterIDAndCredentials()
	step := NewSyncBTPOperatorCredentialsStep(memoryStorage, kubeconfig.NewFakeK8sClientProvider(nil))

	// when
	_, backoff, _ := step.Run(operation, fixUpdateLogger())

	// then — retries on unavailable SKR client
	assert.NotZero(t, backoff)
}

func TestSyncBTPOperatorCredentialsStep_SecretUpdatedOnPartialCredentials(t *testing.T) {
	// given — secret already exists with full credentials
	memoryStorage := storage.NewMemoryStorage()
	scheme := internal.NewSchemeForTests(t)
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))

	existingSecret := &apicorev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      btpmanagercredentials.BtpManagerSecretName,
			Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		},
		Data: map[string][]byte{
			"clientid":     []byte("original-client-id"),
			"clientsecret": []byte("original-secret"),
			"sm_url":       []byte("https://sm.url"),
			"tokenurl":     []byte("https://token.url"),
			"cluster_id":   []byte("cluster-id"),
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existingSecret).Build()

	// In the real pipeline, dto.go merges partial creds with existing DB values before the step runs.
	// The operation therefore carries fully-merged credentials — only clientsecret is new.
	operation := fixUpdateOperationWithClusterIDAndCredentials()
	operation.ProvisioningParameters.ErsContext.SMOperatorCredentials = &internal.ServiceManagerOperatorCredentials{
		ClientID:          "original-client-id",
		ClientSecret:      "rotated-secret",
		ServiceManagerURL: "https://sm.url",
		URL:               "https://token.url",
		XSAppName:         "sample-app-name",
	}
	require.NoError(t, memoryStorage.Operations().InsertOperation(operation))
	step := NewSyncBTPOperatorCredentialsStep(memoryStorage, kubeconfig.NewFakeK8sClientProvider(k8sClient))

	// when
	_, backoff, err := step.Run(operation, fixUpdateLogger())

	// then — only clientsecret updated, other keys preserved from existing secret
	require.NoError(t, err)
	assert.Zero(t, backoff)
	secret := &apicorev1.Secret{}
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		Name:      btpmanagercredentials.BtpManagerSecretName,
	}, secret))
	assert.Equal(t, []byte("rotated-secret"), secret.Data["clientsecret"])
	assert.Equal(t, []byte("original-client-id"), secret.Data["clientid"])
	assert.Equal(t, []byte("https://sm.url"), secret.Data["sm_url"])
	assert.Equal(t, []byte("https://token.url"), secret.Data["tokenurl"])
}

func TestSyncBTPOperatorCredentialsStep_SkipReconciliationLabel_UserManagedSecret(t *testing.T) {
	// given — secret has skip-reconciliation label AND stable fields (sm_url, tokenurl) differ
	// from the incoming credentials — user intentionally manages this secret
	memoryStorage := storage.NewMemoryStorage()
	scheme := internal.NewSchemeForTests(t)
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))

	existingSecret := &apicorev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      btpmanagercredentials.BtpManagerSecretName,
			Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
			Labels: map[string]string{
				btpmanagercredentials.SkipReconciliationLabel: "true",
			},
			ResourceVersion: "1",
		},
		Data: map[string][]byte{
			"clientid":     []byte("different-client-id"),
			"clientsecret": []byte("user-managed-secret"),
			"sm_url":       []byte("https://user-managed-sm.url"),    // differs from incoming creds
			"tokenurl":     []byte("https://user-managed-token.url"), // differs from incoming creds
			"cluster_id":   []byte("cluster-id"),
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existingSecret).Build()

	operation := fixUpdateOperationWithClusterIDAndCredentials()
	operation.ProvisioningParameters.ErsContext.SMOperatorCredentials.ClientSecret = "rotated-secret"
	require.NoError(t, memoryStorage.Operations().InsertOperation(operation))
	step := NewSyncBTPOperatorCredentialsStep(memoryStorage, kubeconfig.NewFakeK8sClientProvider(k8sClient))

	// capture log output
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	// when
	result, backoff, err := step.Run(operation, logger)

	// then — step skips entirely, secret not touched
	require.NoError(t, err)
	assert.Zero(t, backoff)
	secret := &apicorev1.Secret{}
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		Name:      btpmanagercredentials.BtpManagerSecretName,
	}, secret))
	assert.Equal(t, "1", secret.ResourceVersion, "secret must not be written when user manages it")
	assert.Equal(t, "true", secret.Labels[btpmanagercredentials.SkipReconciliationLabel], "skip-reconciliation label must be preserved")

	// then — description records the user-managed skip outcome
	assert.Contains(t, result.Description, "user manages this secret")

	// then — log explains WHY the skip happened (visible in Plutono by runtimeID)
	logOutput := logBuf.String()
	assert.True(t, strings.Contains(logOutput, "skip-reconciliation label"),
		"expected skip-reconciliation label message in logs, got: %s", logOutput)
	assert.True(t, strings.Contains(logOutput, operation.RuntimeID),
		"expected runtimeID in skip log, got: %s", logOutput)

	// then — a BTP secret sync action records the skip outcome
	assertSingleBTPSyncAction(t, memoryStorage, operation.InstanceID, "user manages this secret")
}

func TestSyncBTPOperatorCredentialsStep_SkipReconciliationLabel_RotationOnly(t *testing.T) {
	// given — secret has skip-reconciliation label but stable fields (sm_url, tokenurl) match
	// the incoming credentials — the label was set only to protect the secret during rotation
	memoryStorage := storage.NewMemoryStorage()
	scheme := internal.NewSchemeForTests(t)
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))

	operation := fixUpdateOperationWithClusterIDAndCredentials()
	creds := operation.ProvisioningParameters.ErsContext.SMOperatorCredentials
	operation.ProvisioningParameters.ErsContext.SMOperatorCredentials.ClientSecret = "rotated-secret"

	// secret has the same clientid/sm_url/tokenurl as the incoming creds, but old clientsecret
	existingSecret := &apicorev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      btpmanagercredentials.BtpManagerSecretName,
			Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
			Labels: map[string]string{
				btpmanagercredentials.SkipReconciliationLabel: "true",
			},
			ResourceVersion: "1",
		},
		Data: map[string][]byte{
			"clientid":     []byte(creds.ClientID),
			"clientsecret": []byte("old-secret"),
			"sm_url":       []byte(creds.ServiceManagerURL),
			"tokenurl":     []byte(creds.URL),
			"cluster_id":   []byte(operation.InstanceDetails.ServiceManagerClusterID),
		},
	}
	require.NoError(t, memoryStorage.Operations().InsertOperation(operation))
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existingSecret).Build()
	step := NewSyncBTPOperatorCredentialsStep(memoryStorage, kubeconfig.NewFakeK8sClientProvider(k8sClient))

	// capture log output
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	// when
	result, backoff, err := step.Run(operation, logger)

	// then — label removed and new clientsecret written
	require.NoError(t, err)
	assert.Zero(t, backoff)
	secret := &apicorev1.Secret{}
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		Name:      btpmanagercredentials.BtpManagerSecretName,
	}, secret))
	assert.Equal(t, []byte("rotated-secret"), secret.Data["clientsecret"], "new clientsecret must be written")
	assert.NotEqual(t, "true", secret.Labels[btpmanagercredentials.SkipReconciliationLabel], "skip-reconciliation label must be removed")
	assert.Contains(t, result.Description, "skip-reconciliation label removed", "description must record label removal")

	// then — log records that label was removed
	logOutput := logBuf.String()
	assert.True(t, strings.Contains(logOutput, "removing label"),
		"expected label-removal message in logs, got: %s", logOutput)

	// then — a BTP secret sync action records the rotation outcome
	assertSingleBTPSyncAction(t, memoryStorage, operation.InstanceID, "skip-reconciliation label removed")
}

func TestSyncBTPOperatorCredentialsStep_SkipReconciliationLabel_ClusterIDDiffers_CredentialsUpdatedLabelAndClusterIDKept(t *testing.T) {
	// given — secret has skip-reconciliation label, clientid and tokenurl match the incoming
	// credentials, but cluster_id differs (unexpected, out-of-band change). The credentials must
	// be rotated, while the existing cluster_id and the skip-reconciliation label are preserved.
	memoryStorage := storage.NewMemoryStorage()
	scheme := internal.NewSchemeForTests(t)
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))

	operation := fixUpdateOperationWithClusterIDAndCredentials()
	creds := operation.ProvisioningParameters.ErsContext.SMOperatorCredentials
	operation.ProvisioningParameters.ErsContext.SMOperatorCredentials.ClientSecret = "rotated-secret"

	existingSecret := &apicorev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      btpmanagercredentials.BtpManagerSecretName,
			Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
			Labels: map[string]string{
				btpmanagercredentials.SkipReconciliationLabel: "true",
			},
			ResourceVersion: "1",
		},
		Data: map[string][]byte{
			"clientid":     []byte(creds.ClientID),
			"clientsecret": []byte("old-secret"),
			"sm_url":       []byte(creds.ServiceManagerURL),
			"tokenurl":     []byte(creds.URL),
			"cluster_id":   []byte("unexpected-cluster-id"),
		},
	}
	require.NoError(t, memoryStorage.Operations().InsertOperation(operation))
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existingSecret).Build()
	step := NewSyncBTPOperatorCredentialsStep(memoryStorage, kubeconfig.NewFakeK8sClientProvider(k8sClient))

	// when
	result, backoff, err := step.Run(operation, fixUpdateLogger())

	// then — credentials rotated, but cluster_id and label preserved
	require.NoError(t, err)
	assert.Zero(t, backoff)
	secret := &apicorev1.Secret{}
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		Name:      btpmanagercredentials.BtpManagerSecretName,
	}, secret))
	assert.Equal(t, []byte("rotated-secret"), secret.Data["clientsecret"], "clientsecret must be rotated")
	assert.Equal(t, []byte(creds.ClientID), secret.Data["clientid"], "clientid must match incoming credentials")
	assert.Equal(t, []byte(creds.ServiceManagerURL), secret.Data["sm_url"], "sm_url must match incoming credentials")
	assert.Equal(t, []byte(creds.URL), secret.Data["tokenurl"], "tokenurl must match incoming credentials")
	assert.Equal(t, []byte("unexpected-cluster-id"), secret.Data["cluster_id"], "existing cluster_id must be preserved")
	assert.Equal(t, "true", secret.Labels[btpmanagercredentials.SkipReconciliationLabel], "skip-reconciliation label must be kept")
	assert.Contains(t, result.Description, "cluster ID and skip-reconciliation label preserved")

	// then — a BTP secret sync action records the cluster_id-preserving rotation outcome
	assertSingleBTPSyncAction(t, memoryStorage, operation.InstanceID, "cluster ID and skip-reconciliation label preserved")
}

func TestSyncBTPOperatorCredentialsStep_IncompleteCredsFailsOperation(t *testing.T) {
	// given — credentials missing ClientID and no existing secret on cluster
	memoryStorage := storage.NewMemoryStorage()
	scheme := internal.NewSchemeForTests(t)
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	operation := fixUpdateOperationWithClusterIDAndCredentials()
	operation.ProvisioningParameters.ErsContext.SMOperatorCredentials = &internal.ServiceManagerOperatorCredentials{
		ClientID:          "",
		ClientSecret:      "secret",
		ServiceManagerURL: "https://sm.url",
		URL:               "https://token.url",
	}
	require.NoError(t, memoryStorage.Operations().InsertOperation(operation))
	step := NewSyncBTPOperatorCredentialsStep(memoryStorage, kubeconfig.NewFakeK8sClientProvider(k8sClient))

	// when
	processedOperation, backoff, _ := step.Run(operation, fixUpdateLogger())

	// then — no existing secret to fall back on, so operation fails permanently
	assert.Zero(t, backoff)
	assert.Equal(t, domain.Failed, processedOperation.State)
}

func TestSyncBTPOperatorCredentialsStep_IncompleteCredsSkipsWhenSecretExists(t *testing.T) {
	// given — credentials missing ClientID but existing secret is already on the cluster
	memoryStorage := storage.NewMemoryStorage()
	scheme := internal.NewSchemeForTests(t)
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))

	existingSecret := &apicorev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            btpmanagercredentials.BtpManagerSecretName,
			Namespace:       btpmanagercredentials.BtpManagerSecretNamespace,
			ResourceVersion: "1",
		},
		Data: map[string][]byte{
			"clientid":     []byte("original-client-id"),
			"clientsecret": []byte("original-secret"),
			"sm_url":       []byte("https://sm.url"),
			"tokenurl":     []byte("https://token.url"),
			"cluster_id":   []byte("cluster-id"),
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existingSecret).Build()

	operation := fixUpdateOperationWithClusterIDAndCredentials()
	operation.ProvisioningParameters.ErsContext.SMOperatorCredentials = &internal.ServiceManagerOperatorCredentials{
		ClientID:          "",
		ClientSecret:      "secret",
		ServiceManagerURL: "https://sm.url",
		URL:               "https://token.url",
	}
	require.NoError(t, memoryStorage.Operations().InsertOperation(operation))
	step := NewSyncBTPOperatorCredentialsStep(memoryStorage, kubeconfig.NewFakeK8sClientProvider(k8sClient))

	// when
	result, backoff, err := step.Run(operation, fixUpdateLogger())

	// then — existing secret preserved, operation not failed
	require.NoError(t, err)
	assert.Zero(t, backoff)
	assert.NotEqual(t, domain.Failed, result.State)
	secret := &apicorev1.Secret{}
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		Name:      btpmanagercredentials.BtpManagerSecretName,
	}, secret))
	assert.Equal(t, "1", secret.ResourceVersion, "existing secret must not be overwritten")
	assert.Contains(t, result.Description, "incomplete credentials but existing secret preserved")
}

func TestSyncBTPOperatorCredentialsStep_UserManagedSecretThenStableFieldsRealign_SecretUpdatedOnResend(t *testing.T) {
	// Reproduces the dev scenario: an instance is provisioned normally (secret exists on the
	// cluster). The user then sets the skip-reconciliation label AND changes the secret's clientid
	// out-of-band. A credentials update keeping the original clientid (only clientsecret rotated) is
	// skipped, because the secret's stable fields now differ — the step treats it as user-managed and
	// leaves it untouched. The user later reverts the clientid back to the original. Resending the
	// exact same credentials must then update the secret, because the stable fields realign.
	memoryStorage := storage.NewMemoryStorage()
	scheme := internal.NewSchemeForTests(t)
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	// provisioning value of clientid — the stable field that must match for a rotation
	const provisioningClientID = "sample-client-id"

	// step 1: provisioning writes the secret with the provisioning credentials
	operation := fixUpdateOperationWithClusterIDAndCredentials()
	require.NoError(t, memoryStorage.Operations().InsertOperation(operation))
	step := NewSyncBTPOperatorCredentialsStep(memoryStorage, kubeconfig.NewFakeK8sClientProvider(k8sClient))
	_, _, err := step.Run(operation, fixUpdateLogger())
	require.NoError(t, err)
	assertUpdateSecretContent(t, k8sClient, operation.ProvisioningParameters.ErsContext.SMOperatorCredentials, operation.InstanceDetails.ServiceManagerClusterID)

	// step 2: user sets skip-reconciliation label AND changes clientid out-of-band
	secret := &apicorev1.Secret{}
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		Name:      btpmanagercredentials.BtpManagerSecretName,
	}, secret))
	if secret.Labels == nil {
		secret.Labels = map[string]string{}
	}
	secret.Labels[btpmanagercredentials.SkipReconciliationLabel] = "true"
	secret.Data["clientid"] = []byte("different-client-id")
	require.NoError(t, k8sClient.Update(context.Background(), secret))

	// step 3: update with the provisioning clientid, only clientsecret rotated. The secret's clientid
	// now differs, so the step treats it as user-managed and leaves it untouched.
	operation.ProvisioningParameters.ErsContext.SMOperatorCredentials.ClientID = provisioningClientID
	operation.ProvisioningParameters.ErsContext.SMOperatorCredentials.ClientSecret = "rotated-secret"
	result, backoff, err := step.Run(operation, fixUpdateLogger())
	require.NoError(t, err)
	assert.Zero(t, backoff)
	assert.Contains(t, result.Description, "user manages this secret", "secret with mismatched stable fields must be left untouched")

	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		Name:      btpmanagercredentials.BtpManagerSecretName,
	}, secret))
	assert.Equal(t, []byte("different-client-id"), secret.Data["clientid"], "clientid must be unchanged while user-managed")
	assert.NotEqual(t, []byte("rotated-secret"), secret.Data["clientsecret"], "clientsecret must not be written while user-managed")

	// step 4: user reverts the clientid back to the provisioning value
	secret.Data["clientid"] = []byte(provisioningClientID)
	require.NoError(t, k8sClient.Update(context.Background(), secret))

	// step 5: resend the exact same credentials as in step 3. The stable fields now realign, so the
	// step must write the rotated credentials and remove the skip-reconciliation label.
	result, backoff, err = step.Run(operation, fixUpdateLogger())
	require.NoError(t, err)
	assert.Zero(t, backoff)

	// then — secret now carries the rotated credentials and the label is gone
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		Name:      btpmanagercredentials.BtpManagerSecretName,
	}, secret))
	assert.Equal(t, []byte(provisioningClientID), secret.Data["clientid"])
	assert.Equal(t, []byte("rotated-secret"), secret.Data["clientsecret"], "rotated clientsecret must be written on resend")
	assert.NotEqual(t, "true", secret.Labels[btpmanagercredentials.SkipReconciliationLabel], "skip-reconciliation label must be removed on resend")
	assert.Contains(t, result.Description, "skip-reconciliation label removed")
}

func TestSyncBTPOperatorCredentialsStep_WriteFailsThenResendReconciles(t *testing.T) {
	// Reproduces the DB↔cluster divergence that the always-async behavior guards against:
	//   - secret on the cluster holds credential set A; the DB also holds A; an update to B arrives
	//   - the write to the cluster FAILS (we could not reach the cluster), so the secret stays A
	//     while the DB already holds B — the operation does not finish (it retries)
	//   - the same credentials B are sent again; this time the write succeeds and the secret
	//     becomes B, bringing the cluster back in sync with the DB
	memoryStorage := storage.NewMemoryStorage()
	scheme := internal.NewSchemeForTests(t)
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))

	// secret on the cluster holds credential set A (clientsecret "secret-A")
	existingSecret := &apicorev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      btpmanagercredentials.BtpManagerSecretName,
			Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
			Labels:    btpmanagercredentials.BtpManagerLabels,
		},
		Data: map[string][]byte{
			"clientid":     []byte("sample-client-id"),
			"clientsecret": []byte("secret-A"),
			"sm_url":       []byte("www.service.manager.url.com"),
			"tokenurl":     []byte("www.sample.url.com"),
			"cluster_id":   []byte("cluster-id"),
		},
	}

	// interceptor fails the write (Update) while failWrite is true — simulates "cluster unreachable"
	failWrite := true
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(existingSecret).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if failWrite {
					return fmt.Errorf("simulated cluster write failure")
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()

	// operation carries credential set B (clientsecret "secret-B")
	operation := fixUpdateOperationWithClusterIDAndCredentials()
	operation.ProvisioningParameters.ErsContext.SMOperatorCredentials.ClientSecret = "secret-B"
	require.NoError(t, memoryStorage.Operations().InsertOperation(operation))
	step := NewSyncBTPOperatorCredentialsStep(memoryStorage, kubeconfig.NewFakeK8sClientProvider(k8sClient))

	// when — first run: the write fails, so the step retries and does not finish
	_, backoff, err := step.Run(operation, fixUpdateLogger())

	// then — the operation is retried (non-zero backoff) and the secret still holds A
	require.NoError(t, err)
	assert.NotZero(t, backoff, "a failed cluster write must trigger a retry")
	secret := &apicorev1.Secret{}
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		Name:      btpmanagercredentials.BtpManagerSecretName,
	}, secret))
	assert.Equal(t, []byte("secret-A"), secret.Data["clientsecret"], "secret must still hold A after a failed write")

	// when — the cluster becomes reachable and the same credentials B are resent
	failWrite = false
	result, backoff, err := step.Run(operation, fixUpdateLogger())

	// then — the write succeeds, the secret now holds B (cluster back in sync with the DB)
	require.NoError(t, err)
	assert.Zero(t, backoff)
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		Name:      btpmanagercredentials.BtpManagerSecretName,
	}, secret))
	assert.Equal(t, []byte("secret-B"), secret.Data["clientsecret"], "resend must reconcile the secret to B")
	assert.Equal(t, "sap-btp-manager Secret updated with new credentials", result.Description)
}

func fixUpdateOperationWithClusterIDAndCredentials() internal.Operation {
	operation := fixture.FixUpdatingOperation("operation-id", "inst-id")
	operation.RuntimeID = "runtime-id"
	operation.InstanceDetails.ServiceManagerClusterID = "cluster-id"
	operation.ProvisioningParameters.ErsContext.SMOperatorCredentials = &internal.ServiceManagerOperatorCredentials{
		ClientID:          "sample-client-id",
		ClientSecret:      "sample-client-secret",
		ServiceManagerURL: "www.service.manager.url.com",
		URL:               "www.sample.url.com",
		XSAppName:         "sample-app-name",
	}
	return operation
}

func assertUpdateSecretContent(t *testing.T, k8sClient client.Client, creds *internal.ServiceManagerOperatorCredentials, clusterID string) {
	t.Helper()
	secret := &apicorev1.Secret{}
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: btpmanagercredentials.BtpManagerSecretNamespace,
		Name:      btpmanagercredentials.BtpManagerSecretName,
	}, secret))
	assert.Equal(t, []byte(creds.ClientID), secret.Data["clientid"])
	assert.Equal(t, []byte(creds.ClientSecret), secret.Data["clientsecret"])
	assert.Equal(t, []byte(creds.ServiceManagerURL), secret.Data["sm_url"])
	assert.Equal(t, []byte(creds.URL), secret.Data["tokenurl"])
	assert.Equal(t, []byte(clusterID), secret.Data["cluster_id"])
	assert.Equal(t, btpmanagercredentials.BtpManagerLabels, secret.Labels)
	assert.Equal(t, btpmanagercredentials.BtpManagerAnnotations, secret.Annotations)
}

func fixUpdateLogger() *slog.Logger {
	return slog.Default()
}

// assertSingleBTPSyncAction asserts exactly one BTP secret sync action was recorded for the
// instance and that its message contains the given substring.
func assertSingleBTPSyncAction(t *testing.T, st storage.BrokerStorage, instanceID, messageContains string) {
	t.Helper()
	actions, err := st.Actions().ListActionsByInstanceID(instanceID)
	require.NoError(t, err)
	var syncActions []pkg.Action
	for _, a := range actions {
		if a.Type == pkg.BTPSecretSyncActionType {
			syncActions = append(syncActions, a)
		}
	}
	require.Len(t, syncActions, 1, "expected exactly one BTP secret sync action")
	assert.Contains(t, syncActions[0].Message, messageContains)
}
