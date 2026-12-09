package btpmgrcreds

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"

	"github.com/kyma-project/kyma-environment-broker/internal"
	"github.com/kyma-project/kyma-environment-broker/internal/kubeconfig"
	"github.com/kyma-project/kyma-environment-broker/internal/storage"
	"github.com/kyma-project/kyma-environment-broker/internal/storage/dbmodel"

	"github.com/prometheus/client_golang/prometheus"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	BtpManagerSecretName      = "sap-btp-manager"
	BtpManagerSecretNamespace = "kyma-system"
)

var (
	BtpManagerLabels      = map[string]string{"app.kubernetes.io/managed-by": keb, "app.kubernetes.io/watched-by": keb}
	BtpManagerAnnotations = map[string]string{"Warning": "This secret is generated. Do not edit!"}
	KymaGvk               = schema.GroupVersionKind{Group: "operator.kyma-project.io", Version: "v1beta2", Kind: "Kyma"}
)

const (
	keb                     = "kcp-kyma-environment-broker"
	kcpNamespace            = "kcp-system"
	instanceIdLabel         = "kyma-project.io/instance-id"
	SkipReconciliationLabel = "kyma-project.io/skip-reconciliation"
)

const (
	secretClientId     = "clientid"
	secretClientSecret = "clientsecret"
	secretSmUrl        = "sm_url"
	secretTokenUrl     = "tokenurl"
	secretClusterId    = "cluster_id"
)

type K8sClientProvider interface {
	K8sClientForRuntimeID(rid string) (client.Client, error)
}

type Manager struct {
	ctx               context.Context
	instances         storage.Instances
	kcpK8sClient      client.Client
	dryRun            bool
	k8sClientProvider K8sClientProvider
	logger            *slog.Logger
}

func NewManager(ctx context.Context, kcpK8sClient client.Client, instanceDb storage.Instances, logs *slog.Logger, dryRun bool) *Manager {
	return &Manager{
		ctx:               ctx,
		instances:         instanceDb,
		kcpK8sClient:      kcpK8sClient,
		dryRun:            dryRun,
		logger:            logs,
		k8sClientProvider: kubeconfig.NewK8sClientFromSecretProvider(kcpK8sClient),
	}
}

func (s *Manager) MatchInstance(kymaName string) (*internal.Instance, error) {
	kyma := &unstructured.Unstructured{}
	kyma.SetGroupVersionKind(KymaGvk)
	err := s.kcpK8sClient.Get(s.ctx, client.ObjectKey{
		Namespace: kcpNamespace,
		Name:      kymaName,
	}, kyma)
	if err != nil && errors.IsNotFound(err) {
		return nil, fmt.Errorf("not found secret with name %s on cluster : %s", kymaName, err)
	} else if err != nil {
		return nil, fmt.Errorf("unexpected error while getting secret %s from cluster : %s", kymaName, err)
	}
	s.logger.Info(fmt.Sprintf("found kyma CR on kcp for kyma name: %s", kymaName))
	labels := kyma.GetLabels()
	instanceId, ok := labels[instanceIdLabel]
	if !ok {
		return nil, fmt.Errorf("not found instance for kyma name %s : %s", kymaName, err)
	}
	s.logger.Info(fmt.Sprintf("found instance id %s for kyma name %s", instanceId, kymaName))
	instance, err := s.instances.GetByID(instanceId)
	if err != nil {
		return nil, fmt.Errorf("while getting instance %s from db %s", instanceId, err)
	}
	s.logger.Info(fmt.Sprintf("instance %s found in db", instance.InstanceID))
	return instance, err
}

// SkipDiff describes how a skipped secret differs from the DB state.
// All fields are only meaningful when the secret carries skip-reconciliation=true.
type SkipDiff struct {
	diffClusterID bool
	diffClientID  bool
	diffSmURL     bool
	diffOther     bool // any of clientid, clientsecret, tokenurl differs while cluster_id and sm_url match
}

func (s *Manager) ReconcileAll(metrics *Metrics) (ReconcileStats, error) {
	const workers = 16

	instances, err := s.GetReconcileCandidates()
	if err != nil {
		return ReconcileStats{}, err
	}
	s.logger.Info(fmt.Sprintf("processing %d instances as candidates with %d workers", len(instances), workers))

	type result struct {
		instance internal.Instance
		updated  bool
		skipped  bool
		skipDiff SkipDiff
		err      error
	}

	work := make(chan internal.Instance, len(instances))
	for _, inst := range instances {
		work <- inst
	}
	close(work)

	results := make(chan result, len(instances))

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for instance := range work {
				updated, skipped, skipDiff, err := s.ReconcileSecretForInstance(&instance)
				results <- result{instance: instance, updated: updated, skipped: skipped, skipDiff: skipDiff, err: err}
			}
		}()
	}
	wg.Wait()
	close(results)

	updateDone, updateNotDoneDueError, updateNotDoneDueOkState, skippedCount := 0, 0, 0, 0
	skippedDiffClusterIDSameSmURL, skippedDiffClusterIDDiffSmURL, skippedSameClusterIDDiffSmURL, skippedSameClusterIDSameSmURLOtherDiff := 0, 0, 0, 0
	skippedSameClientIDSameSMUrl, skippedDiffClientId, skippedSMUrl := 0, 0, 0
	skippedDiffClusterIDSameSmURLSameClientID := 0
	for r := range results {
		if r.err != nil {
			s.logger.Error(fmt.Sprintf("while doing update, for instance: %s, %s", r.instance.InstanceID, r.err))
			updateNotDoneDueError++
			continue
		}
		s.updateMetrics(metrics, r.instance, r.skipped)
		if r.skipped {
			s.logger.Info(fmt.Sprintf("skipping instance %s", r.instance.InstanceID))
			skippedCount++
			switch {
			case r.skipDiff.diffClusterID && !r.skipDiff.diffSmURL:
				skippedDiffClusterIDSameSmURL++
			case r.skipDiff.diffClusterID && r.skipDiff.diffSmURL:
				skippedDiffClusterIDDiffSmURL++
			case !r.skipDiff.diffClusterID && r.skipDiff.diffSmURL:
				skippedSameClusterIDDiffSmURL++
			case !r.skipDiff.diffClusterID && !r.skipDiff.diffSmURL && r.skipDiff.diffOther:
				skippedSameClusterIDSameSmURLOtherDiff++
			}
			if !r.skipDiff.diffClientID && !r.skipDiff.diffSmURL {
				skippedSameClientIDSameSMUrl++
				if r.skipDiff.diffClusterID {
					skippedDiffClusterIDSameSmURLSameClientID++
				}
			}
			if r.skipDiff.diffClientID {
				skippedDiffClientId++
				s.logger.Info(fmt.Sprintf("skipped instance %s has different client ID in secret vs db", r.instance.InstanceID))
			}
			if r.skipDiff.diffSmURL {
				skippedSMUrl++
			}
			continue
		}
		if r.updated {
			s.logger.Info(fmt.Sprintf("update done for instance %s", r.instance.InstanceID))
			updateDone++
		} else {
			s.logger.Info(fmt.Sprintf("no need to update instance %s", r.instance.InstanceID))
			updateNotDoneDueOkState++
		}
	}
	s.logger.Info(fmt.Sprintf("runtime-reconciler summary: total %d instances: %d skipped, %d are OK, update was needed (and done with success) for %d instances, errors occurred for %d instances",
		len(instances), skippedCount, updateNotDoneDueOkState, updateDone, updateNotDoneDueError))
	s.logger.Info(fmt.Sprintf("runtime-reconciler skipped secrets report summary: total skipped %d, candidates to remove label (same clientid/sm_url): %d, different ClientID: %d different SMURL: %d",
		skippedCount, skippedSameClientIDSameSMUrl, skippedDiffClientId, skippedSMUrl))
	s.logger.Info(fmt.Sprintf("runtime-reconciler skipped secrets with diff cluster_id but same sm_url and client_id: %d", skippedDiffClusterIDSameSmURLSameClientID))
	return ReconcileStats{
		instanceCnt:                   len(instances),
		updatedCnt:                    updateDone,
		updateErrorsCnt:               updateNotDoneDueError,
		skippedCnt:                    skippedCount,
		notChangedCnt:                 updateNotDoneDueOkState,
		skippedDiffClusterIDDiffSmURL: skippedDiffClusterIDDiffSmURL,
	}, nil
}

func (s *Manager) updateMetrics(metrics *Metrics, instance internal.Instance, runtimeSkipped bool) {
	if metrics != nil {
		if runtimeSkipped {
			metrics.skippedSecrets.With(prometheus.Labels{"shoot": instance.InstanceDetails.ShootName, "state": "skipped"}).Set(float64(1))
			metrics.skippedSecrets.With(prometheus.Labels{"shoot": instance.InstanceDetails.ShootName, "state": "reconciled"}).Set(float64(0))
		} else {
			metrics.skippedSecrets.With(prometheus.Labels{"shoot": instance.InstanceDetails.ShootName, "state": "reconciled"}).Set(float64(1))
			metrics.skippedSecrets.With(prometheus.Labels{"shoot": instance.InstanceDetails.ShootName, "state": "skipped"}).Set(float64(0))
		}
	}
}

func (s *Manager) GetReconcileCandidates() ([]internal.Instance, error) {
	allInstances, _, _, err := s.instances.List(dbmodel.InstanceFilter{})
	if err != nil {
		return nil, fmt.Errorf("while getting all instances %s", err)
	}
	s.logger.Info(fmt.Sprintf("total number of instances in db: %d", len(allInstances)))

	var instancesWithinRuntime []internal.Instance
	for _, instance := range allInstances {
		if !instance.Reconcilable {
			s.logger.Info(fmt.Sprintf("skipping instance %s because it is not reconcilable (no runtimeId, last op was deprovisioning or op is in progress)", instance.InstanceID))
			continue
		}

		if instance.Parameters.ErsContext.SMOperatorCredentials == nil || instance.InstanceDetails.ServiceManagerClusterID == "" {
			s.logger.Warn(fmt.Sprintf("skipping instance %s because there are no needed data attached to instance", instance.InstanceID))
			continue
		}

		instancesWithinRuntime = append(instancesWithinRuntime, instance)
		s.logger.Info(fmt.Sprintf("adding instance %s as candidate for reconciliation", instance.InstanceID))
	}

	s.logger.Info(fmt.Sprintf("from total number of instances (%d) took %d as candidates", len(allInstances), len(instancesWithinRuntime)))
	return instancesWithinRuntime, nil
}

func (s *Manager) ReconcileSecretForInstance(instance *internal.Instance) (bool, bool, SkipDiff, error) {
	s.logger.Info(fmt.Sprintf("reconciliation of btp-manager secret started for instance %s", instance.InstanceID))

	futureSecret, err := PrepareSecret(instance.Parameters.ErsContext.SMOperatorCredentials, instance.InstanceDetails.ServiceManagerClusterID)
	if err != nil {
		return false, false, SkipDiff{}, err
	}

	k8sClient, err := s.k8sClientProvider.K8sClientForRuntimeID(instance.RuntimeID)
	if err != nil {
		return false, false, SkipDiff{}, fmt.Errorf("while getting k8sClient for instance %s : %w", instance.InstanceID, err)
	}
	s.logger.Info(fmt.Sprintf("connected to skr with success for instance %s", instance.InstanceID))

	currentSecret := &v1.Secret{}
	err = k8sClient.Get(context.Background(), client.ObjectKey{Name: BtpManagerSecretName, Namespace: BtpManagerSecretNamespace}, currentSecret)
	if err != nil && errors.IsNotFound(err) {
		s.logger.Info(fmt.Sprintf("sap-btp-manager secret for instance: %s not found on cluster", instance.InstanceID))
		if s.dryRun {
			s.logger.Info(fmt.Sprintf("[dry-run] secret for instance %s would be re-created", instance.InstanceID))
		} else {
			if err := CreateOrUpdateSecret(k8sClient, futureSecret, s.logger.With("instanceID", instance.InstanceID)); err != nil {
				return false, false, SkipDiff{}, fmt.Errorf("while re-creating secret in cluster for instance %s", instance.InstanceID)
			}
			s.logger.Info(fmt.Sprintf("sap-btp-manager secret on cluster for instance %s re-created successfully", instance.InstanceID))
		}
		return true, false, SkipDiff{}, nil
	} else if err != nil {
		return false, false, SkipDiff{}, fmt.Errorf("while getting secret from cluster for instance %s : %s", instance.InstanceID, err)
	}

	if value, ok := currentSecret.Labels[SkipReconciliationLabel]; ok && value == "true" {
		s.logger.Info(fmt.Sprintf("skip reconciliation of sap-btp-manager secret for instance %s", instance.InstanceID))
		diff := SkipDiff{
			diffClientID:  string(currentSecret.Data[secretClientId]) != string(futureSecret.Data[secretClientId]),
			diffClusterID: string(currentSecret.Data[secretClusterId]) != string(futureSecret.Data[secretClusterId]),
			diffSmURL:     string(currentSecret.Data[secretSmUrl]) != string(futureSecret.Data[secretSmUrl]),
			diffOther: string(currentSecret.Data[secretClientId]) != string(futureSecret.Data[secretClientId]) ||
				string(currentSecret.Data[secretClientSecret]) != string(futureSecret.Data[secretClientSecret]) ||
				string(currentSecret.Data[secretTokenUrl]) != string(futureSecret.Data[secretTokenUrl]),
		}
		return false, true, diff, nil
	}

	notMatchingKeys, err := s.compareSecrets(currentSecret, futureSecret)
	if err != nil {
		return false, false, SkipDiff{}, fmt.Errorf("validation of secrets failed with unexpected reason for instance: %s : %s", instance.InstanceID, err)
	} else if len(notMatchingKeys) > 0 {
		s.logger.Info(fmt.Sprintf("btp-manager secret on cluster does not match for instance credentials in db : %s, incorrect values for keys: %s", instance.InstanceID, strings.Join(notMatchingKeys, ",")))
		if s.dryRun {
			s.logger.Info(fmt.Sprintf("[dry-run] secret for instance %s would be updated", instance.InstanceID))
		} else {
			if err := CreateOrUpdateSecret(k8sClient, futureSecret, s.logger); err != nil {
				return false, false, SkipDiff{}, fmt.Errorf("while updating secret in cluster for instance %s %s", instance.InstanceID, err)
			}
			s.logger.Info(fmt.Sprintf("btp-manager secret on cluster updated for instance %s to match state from instances db", instance.InstanceID))
		}
		return true, false, SkipDiff{}, nil
	} else {
		s.logger.Info(fmt.Sprintf("instance %s OK: btp-manager secret on cluster match within expected data", instance.InstanceID))
	}

	return false, false, SkipDiff{}, nil
}

// SecretStableFieldsMatch reports whether the clientid and tokenurl in the existing secret
// match the corresponding fields in the incoming credentials.
// These fields never change when only a service binding's clientsecret is rotated.
// A match means the skip-reconciliation label was set for credential rotation, not for user management.
func SecretStableFieldsMatch(existing *v1.Secret, creds *internal.ServiceManagerOperatorCredentials) bool {
	if existing == nil || creds == nil {
		return false
	}
	return reflect.DeepEqual(existing.Data[secretClientId], []byte(creds.ClientID)) &&
		reflect.DeepEqual(existing.Data[secretTokenUrl], []byte(creds.URL))
}

// SecretClusterIDMatches reports whether the cluster_id stored in the existing secret
// matches the given clusterID. The cluster_id is KEB-owned and stable for the instance,
// so a mismatch signals an unexpected secret and callers should not treat it as a rotation.
func SecretClusterIDMatches(existing *v1.Secret, clusterID string) bool {
	if existing == nil {
		return false
	}
	return reflect.DeepEqual(existing.Data[secretClusterId], []byte(clusterID))
}

// SecretSatisfiesDesired reports whether s1 already contains all non-empty values from s2.
// Keys that are empty (or absent) in s2 are ignored — they are treated as "not provided".
func SecretSatisfiesDesired(s1, s2 *v1.Secret) bool {
	for _, key := range []string{secretClientSecret, secretClientId, secretSmUrl, secretTokenUrl, secretClusterId} {
		desired := s2.Data[key]
		if len(desired) == 0 {
			continue
		}
		if !reflect.DeepEqual(s1.Data[key], desired) {
			return false
		}
	}
	return true
}

func (s *Manager) compareSecrets(s1, s2 *v1.Secret) ([]string, error) {
	areSecretEqualByKey := func(key string) (bool, error) {
		currentValue, ok := s1.Data[key]
		if !ok {
			return false, fmt.Errorf("while getting the value for the key %s in the first secret", key)
		}
		expectedValue, ok := s2.Data[key]
		if !ok {
			return false, fmt.Errorf("while getting the value for the key %s in the second secret", key)
		}
		return reflect.DeepEqual(currentValue, expectedValue), nil
	}

	notEqual := make([]string, 0)
	for _, key := range []string{secretClientSecret, secretClientId, secretSmUrl, secretTokenUrl, secretClusterId} {
		equal, err := areSecretEqualByKey(key)
		if err != nil {
			return nil, fmt.Errorf("while comparing values for key %s : %s", key, err)
		}
		if !equal {
			notEqual = append(notEqual, key)
		}
	}

	return notEqual, nil
}

func getKubeConfigSecretName(runtimeId string) string {
	return fmt.Sprintf("kubeconfig-%s", runtimeId)
}

func PrepareSecret(credentials *internal.ServiceManagerOperatorCredentials, clusterID string) (*v1.Secret, error) {
	if credentials == nil || clusterID == "" {
		return nil, fmt.Errorf("empty params given")
	}
	if credentials.ClientID == "" {
		return nil, fmt.Errorf("client Id not set")
	}
	if credentials.ClientSecret == "" {
		return nil, fmt.Errorf("clientsecret not set")
	}
	if credentials.ServiceManagerURL == "" {
		return nil, fmt.Errorf("service manager url not set")
	}
	if credentials.URL == "" {
		return nil, fmt.Errorf("url not set")
	}

	return &v1.Secret{
		TypeMeta: metav1.TypeMeta{Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:        BtpManagerSecretName,
			Namespace:   BtpManagerSecretNamespace,
			Labels:      BtpManagerLabels,
			Annotations: BtpManagerAnnotations,
		},
		Data: map[string][]byte{
			secretClientId:     []byte(credentials.ClientID),
			secretClientSecret: []byte(credentials.ClientSecret),
			secretSmUrl:        []byte(credentials.ServiceManagerURL),
			secretTokenUrl:     []byte(credentials.URL),
			secretClusterId:    []byte(clusterID),
		},
		Type: v1.SecretTypeOpaque,
	}, nil
}

func CreateOrUpdateSecret(k8sClient client.Client, futureSecret *v1.Secret, log *slog.Logger) error {
	if futureSecret == nil {
		return fmt.Errorf("empty secret data given")
	}
	currentSecret := v1.Secret{}
	getErr := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: BtpManagerSecretNamespace, Name: BtpManagerSecretName}, &currentSecret)
	switch {
	case getErr != nil && !errors.IsNotFound(getErr):
		return fmt.Errorf("failed to get the secret for BTP Manager: %s", getErr)
	case getErr != nil && errors.IsNotFound(getErr):
		namespace := &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: BtpManagerSecretNamespace}}
		createErr := k8sClient.Create(context.Background(), namespace)
		if createErr != nil && !errors.IsAlreadyExists(createErr) {
			return fmt.Errorf("could not create %s namespace: %s", BtpManagerSecretNamespace, createErr)
		}

		createErr = k8sClient.Create(context.Background(), futureSecret)
		if createErr != nil {
			return fmt.Errorf("failed to create the secret for BTP Manager: %s", createErr)
		}

		log.Info("the secret for BTP Manager created")
		return nil
	default:
		if !reflect.DeepEqual(currentSecret.Labels, BtpManagerLabels) {
			if currentSecret.Labels[SkipReconciliationLabel] == "true" {
				log.Info(fmt.Sprintf("the skip-reconciliation label will be deleted from secret %s, from now on the secret will be automatically managed by KEB", BtpManagerSecretName))
			} else {
				log.Warn(fmt.Sprintf("the secret %s was not created by KEB and its data will be overwritten", BtpManagerSecretName))
			}
		}

		currentSecret.Data = futureSecret.Data
		currentSecret.ObjectMeta.Labels = futureSecret.ObjectMeta.Labels
		currentSecret.ObjectMeta.Annotations = futureSecret.ObjectMeta.Annotations
		updateErr := k8sClient.Update(context.Background(), &currentSecret)
		if updateErr != nil {
			return fmt.Errorf("failed to update the secret for BTP Manager: %s", updateErr)
		}

		log.Info("the secret for BTP Manager updated")
		return nil
	}
}

// UpdateSecretCredentialsPreservingClusterIDAndLabels updates only the credential data keys
// (clientid, clientsecret, sm_url, tokenurl) on the existing secret, leaving cluster_id,
// labels (including skip-reconciliation) and annotations untouched. It is used when the secret
// carries the skip-reconciliation label and clientid/tokenurl match, but cluster_id differs:
// the credentials are rotated while the unexpected cluster_id and the protective label are kept.
func UpdateSecretCredentialsPreservingClusterIDAndLabels(k8sClient client.Client, existing *v1.Secret, credentials *internal.ServiceManagerOperatorCredentials, log *slog.Logger) error {
	if existing == nil {
		return fmt.Errorf("empty secret given")
	}
	if credentials == nil {
		return fmt.Errorf("empty credentials given")
	}
	if existing.Data == nil {
		existing.Data = map[string][]byte{}
	}
	existing.Data[secretClientId] = []byte(credentials.ClientID)
	existing.Data[secretClientSecret] = []byte(credentials.ClientSecret)
	existing.Data[secretSmUrl] = []byte(credentials.ServiceManagerURL)
	existing.Data[secretTokenUrl] = []byte(credentials.URL)

	if err := k8sClient.Update(context.Background(), existing); err != nil {
		return fmt.Errorf("failed to update the credentials in the secret for BTP Manager: %s", err)
	}
	log.Info("the credentials in the secret for BTP Manager updated, cluster_id and labels preserved")
	return nil
}
