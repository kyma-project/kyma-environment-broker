package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"

	"net/http"
	"testing"

	gardener "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	"github.com/google/uuid"
	imv1 "github.com/kyma-project/infrastructure-manager/api/v1"
	pkg "github.com/kyma-project/kyma-environment-broker/common/runtime"
	"github.com/kyma-project/kyma-environment-broker/internal"
	"github.com/kyma-project/kyma-environment-broker/internal/broker"
	btpmgrcredentials "github.com/kyma-project/kyma-environment-broker/internal/btpmanager/credentials"
	"github.com/kyma-project/kyma-environment-broker/internal/customresources"
	"github.com/kyma-project/kyma-environment-broker/internal/ptr"
	"github.com/pivotal-cf/brokerapi/v12/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const updateRequestPathFormat = "oauth/v2/service_instances/%s?accepts_incomplete=true"

func TestUpdate(t *testing.T) {
	// given
	cfg := fixConfig()
	suite := NewBrokerSuiteTest(t, WithConfig(cfg))
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
						"name": "testing-cluster",
						"oidc": {
							"clientID": "id-initial",
							"signingAlgs": ["PS512"],
                            "issuerURL": "https://issuer.url.com"
						}
			}
   }`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)
	assert.Equal(t, opID, suite.LastOperation(iid).ID)
	// when
	// OSB update:
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com"
       },
		"parameters": {
			"oidc": {
				"clientID": "id-ooo",
				"signingAlgs": ["RS256"],
                "issuerURL": "https://issuer.url.com"
			}
		}
   }`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	upgradeOperationID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
	assert.Equal(t, upgradeOperationID, suite.LastOperation(iid).ID)

	op, err := suite.db.Operations().GetOperationByID(upgradeOperationID)
	require.NoError(t, err)
	assert.Equal(t, "eu-west-1", op.Region)
	assert.Equal(t, "g-account-id", op.GlobalAccountID)

	runtime := suite.GetRuntimeResourceByInstanceID(iid)
	oidc := (*runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig)[0]

	assert.Equal(t, "id-ooo", *oidc.ClientID)
	assert.Equal(t, []string{"RS256"}, oidc.SigningAlgs)
	assert.Equal(t, "https://issuer.url.com", *oidc.IssuerURL)
	assert.Equal(t, "groups", *oidc.GroupsClaim)
	assert.Equal(t, "sub", *oidc.UsernameClaim)
	assert.Equal(t, "-", *oidc.UsernamePrefix)
	assert.Equal(t, []string{"john.smith@email.com"}, runtime.Spec.Security.Administrators)

	suite.AssertKymaResourceExists(opID)
	suite.AssertKymaLabelsExist(opID, map[string]string{
		"kyma-project.io/region":          "eu-west-1",
		"kyma-project.io/platform-region": "cf-eu10",
	})

	stats := suite.GetAnalyticsStats()
	assert.Equal(t, 1, stats.TotalInstances)
	assert.Equal(t, 1, stats.Provisioning.CountFor("oidc"))
	assert.Equal(t, 1, stats.Updates.CountFor("oidc"))
}

func TestUpdateWithACL(t *testing.T) {
	cfg := fixConfig()
	cfg.Broker.ACLEnabledPlans = []string{broker.AWSPlanName}

	suite := NewBrokerSuiteTest(t, WithConfig(cfg))
	defer suite.TearDown()
	iid := uuid.New().String()
	// when
	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu21/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
					"context": {
						"globalaccount_id": "g-account-id",
						"subaccount_id": "sub-id",
						"user_id": "john.smith@email.com"
					},
					"parameters": {
						"name": "testing-cluster",
						"region": "eu-central-1",
						"accessControlList": {
                            "allowedCIDRs": ["1.2.3.0/24"]
                        }
					}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)

	suite.processKIMProvisioningByOperationID(opID)

	// then
	suite.WaitForOperationState(opID, domain.Succeeded)
	suite.AssertRuntimeResourceLabels(opID)

	runtime := suite.GetRuntimeResourceByInstanceID(iid)
	assert.Equal(t, []string{"1.2.3.0/24"}, runtime.Spec.Shoot.Kubernetes.KubeAPIServer.ACL.AllowedCIDRs)

	// update
	resp1 := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu21/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				    "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				    "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
                    "context": {},
					"parameters": {
						"name": "testing-cluster",
						"region": "eu-central-1",
						"accessControlList": {
                            "allowedCIDRs": ["1.2.3.0/24", "1.2.5.0/24"]
                        }
					}
		}`)
	defer func() { _ = resp1.Body.Close() }()

	updadeOperationID := suite.DecodeOperationID(resp1)

	suite.WaitForOperationState(updadeOperationID, domain.Succeeded)

	// update
	resp2 := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu21/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				    "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				    "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
                    "context": {},
					"parameters": {
						"name": "testing-cluster",
						"region": "eu-central-1",
						"oidc": {
                            "clientID": "id-ooo",
                            "signingAlgs": ["RS256"],
                            "issuerURL": "https://issuer.url.com"
                        }
					}
		}`)
	defer func() { _ = resp2.Body.Close() }()

	updadeOperationID = suite.DecodeOperationID(resp2)

	suite.WaitForOperationState(updadeOperationID, domain.Succeeded)

	// then
	runtime = suite.GetRuntimeResourceByInstanceID(iid)
	assert.Equal(t, []string{"1.2.3.0/24", "1.2.5.0/24"}, runtime.Spec.Shoot.Kubernetes.KubeAPIServer.ACL.AllowedCIDRs)

	// update
	resp3 := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu21/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				    "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				    "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
                    "context": {},
					"parameters": {
						"name": "testing-cluster",
						"region": "eu-central-1",
						"accessControlList": {
                            "allowedCIDRs": []
                        }
					}
		}`)
	defer func() { _ = resp3.Body.Close() }()

	updadeOperationID = suite.DecodeOperationID(resp3)

	suite.WaitForOperationState(updadeOperationID, domain.Succeeded)

	// then
	runtime = suite.GetRuntimeResourceByInstanceID(iid)
	assert.Nil(t, runtime.Spec.Shoot.Kubernetes.KubeAPIServer.ACL)

	stats := suite.GetAnalyticsStats()
	assert.Equal(t, 1, stats.TotalInstances)
	assert.Equal(t, 1, stats.Provisioning.CountFor("region"))
	assert.Equal(t, 1, stats.Provisioning.CountFor("accessControlList"))
	assert.Equal(t, 1, stats.Updates.CountFor("accessControlList"))
	assert.Equal(t, 1, stats.Updates.CountFor("oidc"))
}

func TestAddACL(t *testing.T) {
	cfg := fixConfig()
	cfg.Broker.ACLEnabledPlans = []string{broker.AWSPlanName}

	suite := NewBrokerSuiteTest(t, WithConfig(cfg))
	defer suite.TearDown()
	iid := uuid.New().String()
	// when
	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu21/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
					"context": {
						"globalaccount_id": "g-account-id",
						"subaccount_id": "sub-id",
						"user_id": "john.smith@email.com"
					},
					"parameters": {
						"name": "testing-cluster",
						"region": "eu-central-1"
					}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)

	suite.processKIMProvisioningByOperationID(opID)

	// then
	suite.WaitForOperationState(opID, domain.Succeeded)
	suite.AssertRuntimeResourceLabels(opID)

	runtime := suite.GetRuntimeResourceByInstanceID(iid)
	assert.Nil(t, runtime.Spec.Shoot.Kubernetes.KubeAPIServer.ACL)

	// update
	resp1 := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu21/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				    "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				    "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
                    "context": {},
					"parameters": {
						"name": "testing-cluster",
						"region": "eu-central-1",
						"accessControlList": {
                            "allowedCIDRs": ["1.2.3.0/24", "1.2.5.0/24"]
                        }
					}
		}`)
	defer func() { _ = resp1.Body.Close() }()

	updadeOperationID := suite.DecodeOperationID(resp1)

	suite.WaitForOperationState(updadeOperationID, domain.Succeeded)

	// then
	runtime = suite.GetRuntimeResourceByInstanceID(iid)
	assert.Equal(t, []string{"1.2.3.0/24", "1.2.5.0/24"}, runtime.Spec.Shoot.Kubernetes.KubeAPIServer.ACL.AllowedCIDRs)
}

func TestUpdateWithKIM(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
						"name": "testing-cluster",
						"oidc": {
							"clientID": "id-initial",
							"signingAlgs": ["PS512"],
                            "issuerURL": "https://issuer.url.com"
						},
						"region": "eu-central-1"
			}
   }`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.waitForRuntimeAndMakeItReady(opID)

	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	// OSB update:
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com"
       },
		"parameters": {
			"oidc": {
				"clientID": "id-ooo",
				"signingAlgs": ["RS256"],
                "issuerURL": "https://issuer.url.com"
			}
		}
   }`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	upgradeOperationID := suite.DecodeOperationID(resp)

	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
	runtime := suite.GetRuntimeResourceByInstanceID(iid)

	assert.Equal(t, "id-ooo", *(*runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig)[0].ClientID)
}

func TestUpdatePlan(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
						"name": "testing-cluster",
						"region": "eu-central-1"
			}
   }`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.waitForRuntimeAndMakeItReady(opID)

	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "6aae0ff3-89f7-4f12-86de-51466145422e",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
			}
   }`)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOperationID := suite.DecodeOperationID(resp)

	suite.WaitForOperationState(updateOperationID, domain.Succeeded)

	gotInstance := suite.GetInstance(iid)
	assert.Equal(t, "6aae0ff3-89f7-4f12-86de-51466145422e", gotInstance.ServicePlanID)
	assert.Equal(t, "6aae0ff3-89f7-4f12-86de-51466145422e", gotInstance.Parameters.PlanID)
	assert.Equal(t, "build-runtime-aws", gotInstance.ServicePlanName)

	updateOperation := suite.GetOperation(updateOperationID)
	assert.Equal(t, "6aae0ff3-89f7-4f12-86de-51466145422e", updateOperation.ProvisioningParameters.PlanID)

	suite.AssertRuntimeResourceLabels(updateOperationID)
	suite.AssertKymaLabelsExist(updateOperationID, map[string]string{
		customresources.PlanIdLabel:   "6aae0ff3-89f7-4f12-86de-51466145422e",
		customresources.PlanNameLabel: "build-runtime-aws",
	})

	actions, err := suite.db.Actions().ListActionsByInstanceID(iid)
	assert.NoError(t, err)
	require.Len(t, actions, 1)
	assert.Equal(t, actions[0].Type, pkg.PlanUpdateActionType)
	assert.Equal(t, actions[0].Message, "Plan updated from aws (PlanID: 361c511f-f939-4621-b228-d0fb79a1fe15) to build-runtime-aws (PlanID: 6aae0ff3-89f7-4f12-86de-51466145422e).")
	assert.Equal(t, actions[0].OldValue, "361c511f-f939-4621-b228-d0fb79a1fe15")
	assert.Equal(t, actions[0].NewValue, "6aae0ff3-89f7-4f12-86de-51466145422e")
}

func TestUpdatePlanToNotEnabled(t *testing.T) {
	// given
	config := fixConfig()
	config.Broker.EnablePlans = []string{"aws"}
	suite := NewBrokerSuiteTest(t, WithConfig(config))
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
						"name": "testing-cluster",
						"region": "eu-central-1"
			}
   }`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.waitForRuntimeAndMakeItReady(opID)

	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "6aae0ff3-89f7-4f12-86de-51466145422e",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
			}
   }`)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOperationID := suite.DecodeOperationID(resp)

	suite.WaitForOperationState(updateOperationID, domain.Succeeded)

	gotInstance := suite.GetInstance(iid)
	assert.Equal(t, "6aae0ff3-89f7-4f12-86de-51466145422e", gotInstance.ServicePlanID)
	assert.Equal(t, "6aae0ff3-89f7-4f12-86de-51466145422e", gotInstance.Parameters.PlanID)
	assert.Equal(t, "build-runtime-aws", gotInstance.ServicePlanName)

	updateOperation := suite.GetOperation(updateOperationID)
	assert.Equal(t, "6aae0ff3-89f7-4f12-86de-51466145422e", updateOperation.ProvisioningParameters.PlanID)

	suite.AssertRuntimeResourceLabels(updateOperationID)
	suite.AssertKymaLabelsExist(updateOperationID, map[string]string{
		customresources.PlanIdLabel:   "6aae0ff3-89f7-4f12-86de-51466145422e",
		customresources.PlanNameLabel: "build-runtime-aws",
	})

	actions, err := suite.db.Actions().ListActionsByInstanceID(iid)
	assert.NoError(t, err)
	require.Len(t, actions, 1)
	assert.Equal(t, actions[0].Type, pkg.PlanUpdateActionType)
	assert.Equal(t, actions[0].Message, "Plan updated from aws (PlanID: 361c511f-f939-4621-b228-d0fb79a1fe15) to build-runtime-aws (PlanID: 6aae0ff3-89f7-4f12-86de-51466145422e).")
	assert.Equal(t, actions[0].OldValue, "361c511f-f939-4621-b228-d0fb79a1fe15")
	assert.Equal(t, actions[0].NewValue, "6aae0ff3-89f7-4f12-86de-51466145422e")
}

func TestUpdatePlanToNotAvailable(t *testing.T) {
	// given
	config := fixConfig()
	config.Broker.EnablePlans = []string{"aws"}
	suite := NewBrokerSuiteTest(t, WithConfig(config))
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
						"name": "testing-cluster",
						"region": "eu-central-1"
			}
   }`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.waitForRuntimeAndMakeItReady(opID)

	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "6aae0ff3-89f7-4f12-86de-51466145422e",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
			}
   }`)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOperationID := suite.DecodeOperationID(resp)

	suite.WaitForOperationState(updateOperationID, domain.Succeeded)

	gotInstance := suite.GetInstance(iid)
	assert.Equal(t, "6aae0ff3-89f7-4f12-86de-51466145422e", gotInstance.ServicePlanID)
	assert.Equal(t, "6aae0ff3-89f7-4f12-86de-51466145422e", gotInstance.Parameters.PlanID)
	assert.Equal(t, "build-runtime-aws", gotInstance.ServicePlanName)

	updateOperation := suite.GetOperation(updateOperationID)
	assert.Equal(t, "6aae0ff3-89f7-4f12-86de-51466145422e", updateOperation.ProvisioningParameters.PlanID)

	suite.AssertRuntimeResourceLabels(updateOperationID)
	suite.AssertKymaLabelsExist(updateOperationID, map[string]string{
		customresources.PlanIdLabel:   "6aae0ff3-89f7-4f12-86de-51466145422e",
		customresources.PlanNameLabel: "build-runtime-aws",
	})

	actions, err := suite.db.Actions().ListActionsByInstanceID(iid)
	assert.NoError(t, err)
	require.Len(t, actions, 1)
	assert.Equal(t, actions[0].Type, pkg.PlanUpdateActionType)
	assert.Equal(t, actions[0].Message, "Plan updated from aws (PlanID: 361c511f-f939-4621-b228-d0fb79a1fe15) to build-runtime-aws (PlanID: 6aae0ff3-89f7-4f12-86de-51466145422e).")
	assert.Equal(t, actions[0].OldValue, "361c511f-f939-4621-b228-d0fb79a1fe15")
	assert.Equal(t, actions[0].NewValue, "6aae0ff3-89f7-4f12-86de-51466145422e")
}

func TestUpdateFailedInstance(t *testing.T) {
	// given
	cfg := fixConfig()
	cfg.StepTimeouts.CheckRuntimeResourceCreate = cfg.StepTimeouts.CheckRuntimeResourceCreate / testSuiteSpeedUpFactor

	suite := NewBrokerSuiteTest(t, WithConfig(cfg))
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
						"name": "testing-cluster"
				}
   }`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	// just wait for timeout and failed operation
	suite.WaitForOperationState(opID, domain.Failed)

	// when
	// OSB update:
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com"
       },
		"parameters": {
			"oidc": {
				"clientID": "id-ooo",
				"signingAlgs": ["RSA256"],
                "issuerURL": "https://issuer.url.com"
			}
		}
   }`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	errResponse := suite.DecodeErrorResponse(resp)

	assert.Equal(t, "Unable to process an update of a failed instance", errResponse.Description)
}

func TestSyncUpdates(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
						"name": "testing-cluster"
						
			}
   }`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	// OSB update:
	resp1 := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com"
       },
		"parameters": {
		}
   }`)
	defer func() { _ = resp1.Body.Close() }()

	// then
	assert.Equal(t, http.StatusOK, resp1.StatusCode)

	// when
	// OSB update, OIDC is being changed
	resp2 := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com"
       },
		"parameters": {
            "oidc": {
				"clientID": "id-ooo",
				"signingAlgs": ["RS256"],
                "issuerURL": "https://issuer.url.com"
			}
		}
   }`)
	defer func() { _ = resp2.Body.Close() }()

	assert.Equal(t, http.StatusAccepted, resp2.StatusCode)

	// second update when the previous did not finish yet
	// when
	// OSB update, OIDC is being changed
	resp3 := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com"
       },
		"parameters": {
            "oidc": {
				"clientID": "id-ooo-changed",
				"signingAlgs": ["RS256"],
                "issuerURL": "https://issuer.url.com"
			}
		}
   }`)
	defer func() { _ = resp3.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp3.StatusCode)
	// assert operation IDs
}

// squeeze scenario
func TestMultipleUpdates(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
						"name": "testing-cluster",
                        "machineType":"m6i.large",
                        "region":"us-east-1"
                    }
						
			}
   }`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	// OSB update:
	resp1 := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com"
       },
		"parameters": {
		}
   }`)
	defer func() { _ = resp1.Body.Close() }()

	// then
	assert.Equal(t, http.StatusOK, resp1.StatusCode)

	// set runtime state to Pending to simulate the situation when the previous update did not finish yet
	suite.SetRuntimeResourceStateByInstanceId(iid, imv1.RuntimeStatePending)

	// when
	// OSB update, machine type is changed
	resp2 := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       "context":{},
		"parameters": {
            "machineType":"m6i.xlarge"
		}
   }`)
	defer func() { _ = resp2.Body.Close() }()
	op2ID := suite.DecodeOperationID(resp2)
	assert.Equal(t, http.StatusAccepted, resp2.StatusCode)

	//time.Sleep(2 * time.Millisecond)

	// second update when the previous did not finish yet
	// when
	resp3 := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       "context":{},
		"parameters": {
            "machineType":"m6i.xlarge"
		}
   }`)
	defer func() { _ = resp3.Body.Close() }()
	op3ID := suite.DecodeOperationID(resp3)
	assert.Equal(t, http.StatusAccepted, resp3.StatusCode)
	assert.Equal(t, op2ID, op3ID, fmt.Sprintf("expected %s but was one of previous operation IDs: %s", op2ID, opID))

	// third update when the previous did not finish yet, this update changes some parameters
	// when
	// OSB update, OIDC is being changed
	resp4 := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       "context":{},
		"parameters": {
            "machineType":"m6i.2xlarge"
		}
    }`)
	defer func() { _ = resp4.Body.Close() }()
	op4ID := suite.DecodeOperationID(resp4)
	assert.Equal(t, http.StatusAccepted, resp4.StatusCode)
	assert.NotEqual(t, op2ID, op4ID)

	// last update when the previous did not finish yet
	// when
	// OSB update, no changes
	resp5 := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       "context":{},
		"parameters": {
            "machineType":"m6i.2xlarge"
		}
    }`)
	defer func() { _ = resp5.Body.Close() }()
	op5ID := suite.DecodeOperationID(resp5)
	assert.Equal(t, http.StatusAccepted, resp5.StatusCode)
	assert.Equal(t, op4ID, op5ID)

	suite.SetRuntimeResourceStateByInstanceId(iid, imv1.RuntimeStateReady)
}

func TestUpdate_SapConvergedCloud(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu20/v2/service_instances/%s?accepts_incomplete=true&plan_id=03b812ac-c991-4528-b5bd-08b303523a63&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "03b812ac-c991-4528-b5bd-08b303523a63",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
						"name": "testing-cluster",
						"oidc": {
							"clientID": "id-initial",
							"signingAlgs": ["PS512"],
                            "issuerURL": "https://issuer.url.com"
						},
						"region": "eu-de-1"

			}
   }`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	// OSB update:
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu20/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "03b812ac-c991-4528-b5bd-08b303523a63",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com"
       },
		"parameters": {
			"oidc": {
				"clientID": "id-ooo",
				"signingAlgs": ["RS256"],
                "issuerURL": "https://issuer.url.com"
			}
		}
   }`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	upgradeOperationID := suite.DecodeOperationID(resp)

	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)

	runtime := suite.GetRuntimeResourceByInstanceID(iid)
	oidc := runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig
	assert.Equal(t, "id-ooo", *(*oidc)[0].ClientID)
	assert.Equal(t, []string{"RS256"}, (*oidc)[0].SigningAlgs)
	assert.Equal(t, "https://issuer.url.com", *(*oidc)[0].IssuerURL)
	assert.Equal(t, "groups", *(*oidc)[0].GroupsClaim)
	assert.Equal(t, "sub", *(*oidc)[0].UsernameClaim)
	assert.Equal(t, "-", *(*oidc)[0].UsernamePrefix)
	assert.Equal(t, []string{"john.smith@email.com"}, runtime.Spec.Security.Administrators)

	suite.AssertKymaResourceExists(opID)
	suite.AssertKymaLabelsExist(opID, map[string]string{
		"kyma-project.io/region":          "eu-de-1",
		"kyma-project.io/platform-region": "cf-eu20",
	})
}

func TestUpdateDeprovisioningInstance(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
						"name": "testing-cluster"
				}
   }`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)

	// deprovision
	resp = suite.CallAPI("DELETE", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		``)
	depOpID := suite.DecodeOperationID(resp)

	suite.WaitForOperationState(depOpID, domain.InProgress)

	// when
	// OSB update:
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com"
       },
		"parameters": {
			"oidc": {
				"clientID": "id-ooo",
				"signingAlgs": ["RSA256"],
                "issuerURL": "https://issuer.url.com"
			}
		}
   }`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	errResponse := suite.DecodeErrorResponse(resp)

	assert.Equal(t, "Unable to process an update of a deprovisioned instance", errResponse.Description)
}

func TestUpdateWithNoOIDCParams(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	// OSB update:
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com"
       },
		"parameters": {
		}
   }`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	runtime := suite.GetRuntimeResourceByInstanceID(iid)
	oidc := runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig
	assert.Equal(t, defaultOIDCValues().ClientID, *(*oidc)[0].ClientID)
	assert.Equal(t, defaultOIDCValues().SigningAlgs, (*oidc)[0].SigningAlgs)
	assert.Equal(t, defaultOIDCValues().IssuerURL, *(*oidc)[0].IssuerURL)
	assert.Equal(t, defaultOIDCValues().GroupsClaim, *(*oidc)[0].GroupsClaim)
	assert.Equal(t, defaultOIDCValues().UsernameClaim, *(*oidc)[0].UsernameClaim)
	assert.Equal(t, defaultOIDCValues().UsernamePrefix, *(*oidc)[0].UsernamePrefix)
	assert.Equal(t, []string{"john.smith@email.com"}, runtime.Spec.Security.Administrators)

	suite.AssertKymaResourceExists(opID)
	suite.AssertKymaLabelsExist(opID, map[string]string{
		"kyma-project.io/region":          "eu-west-1",
		"kyma-project.io/platform-region": "cf-eu10",
	})

}

func TestUpdateWithNoOidcOnUpdate(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster",
				"oidc": {
					"clientID": "id-ooo",
					"signingAlgs": ["RS256"],
					"issuerURL": "https://issuer.url.com"
				}
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	// OSB update:
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com"
       },
		"parameters": {
			
		}
   }`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	runtime := suite.GetRuntimeResourceByInstanceID(iid)
	oidc := runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig
	assert.Equal(t, "id-ooo", *(*oidc)[0].ClientID)
	assert.Equal(t, []string{"RS256"}, (*oidc)[0].SigningAlgs)
	assert.Equal(t, "https://issuer.url.com", *(*oidc)[0].IssuerURL)
	assert.Equal(t, "groups", *(*oidc)[0].GroupsClaim)
	assert.Equal(t, "sub", *(*oidc)[0].UsernameClaim)
	assert.Equal(t, "-", *(*oidc)[0].UsernamePrefix)
	assert.Equal(t, []string{"john.smith@email.com"}, runtime.Spec.Security.Administrators)
}

func TestUpdateContext(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster",
				"oidc": {
					"clientID": "id-ooo",
					"signingAlgs": ["RS384"],
					"issuerURL": "https://issuer.url.com"
				}
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	// OSB update
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com"
       }
   }`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	suite.AssertKymaResourceExists(opID)
	suite.AssertKymaLabelsExist(opID, map[string]string{
		"kyma-project.io/region":          "eu-west-1",
		"kyma-project.io/platform-region": "cf-eu10",
	})

}

func TestKymaResourceNameAndGardenerClusterNameAfterUnsuspension(t *testing.T) {
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)

	suite.WaitForOperationState(opID, domain.Succeeded)

	suite.Log("*** Suspension ***")

	// Process Suspension
	// OSB context update (suspension)
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com",
           "active": false
       }
   }`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	suspensionOpID := suite.WaitForLastOperation(iid, domain.InProgress)

	suite.FinishDeprovisioningOperationByKIM(suspensionOpID)
	suite.WaitForOperationState(suspensionOpID, domain.Succeeded)

	// OSB update
	suite.Log("*** Unsuspension ***")
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com",
			"active": true
       }
       
   }`)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	suite.processKIMProvisioningByInstanceID(iid)

	// the old Kyma resource not exists
	suite.AssertKymaResourceNotExists(opID)
	instance := suite.GetInstance(iid)
	assert.Equal(t, instance.RuntimeID, instance.InstanceDetails.KymaResourceName)
	//time.Sleep(time.Second)
	suite.AssertKymaResourceExistsByInstanceID(iid)
}

func TestUpdateOidcForSuspendedInstance(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster",
				"oidc": {
					"clientID": "id-ooo",
					"signingAlgs": ["RS256"],
					"issuerURL": "https://issuer.url.com"
				}
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	suite.Log("*** Suspension ***")

	// Process Suspension
	// OSB context update (suspension)
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com",
           "active": false
       }
   }`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	suspensionOpID := suite.WaitForLastOperation(iid, domain.InProgress)

	suite.FinishDeprovisioningOperationByKIM(suspensionOpID)
	suite.WaitForOperationState(suspensionOpID, domain.Succeeded)

	// WHEN
	// OSB update
	suite.Log("*** Update ***")
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com"
       },
       "parameters": {
       		"oidc": {
				"clientID": "id-oooxx",
				"signingAlgs": ["RS256"],
                "issuerURL": "https://issuer.url.com"
			}
       }
   }`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// THEN
	instance := suite.GetInstance(iid)
	assert.Equal(t, "id-oooxx", instance.Parameters.Parameters.OIDC.ClientID)

	// Start unsuspension
	// OSB update (unsuspension)
	suite.Log("*** Update (unsuspension) ***")
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com",
           "active": true
       }
   }`)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	// WHEN
	suite.processKIMProvisioningByInstanceID(iid)

	// THEN
	suite.WaitForLastOperation(iid, domain.Succeeded)
	instance = suite.GetInstance(iid)
	assert.Equal(t, "id-oooxx", instance.Parameters.Parameters.OIDC.ClientID)

	runtime := suite.GetRuntimeResourceByInstanceID(iid)
	assert.Equal(t, "id-oooxx", *(*runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig)[0].ClientID)

	suite.AssertKymaResourceNotExists(opID)
	suite.AssertKymaResourceExistsByInstanceID(iid)
}

func TestUpdateNotExistingInstance(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster",
				"oidc": {
					"clientID": "id-ooo",
					"signingAlgs": ["RS256"],
					"issuerURL": "https://issuer.url.com"
				}
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// provisioning done, let's start an update

	// when
	resp = suite.CallAPI("PATCH", "oauth/cf-eu10/v2/service_instances/not-existing",
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "4deee563-e5ec-4731-b9b1-53b42d855f0c",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com"
       }
   }`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	suite.AssertKymaResourceExists(opID)
	suite.AssertKymaLabelsExist(opID, map[string]string{
		"kyma-project.io/region":          "eu-west-1",
		"kyma-project.io/platform-region": "cf-eu10",
	})
}

func TestUpdateDefaultAdminNotChanged(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", id),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
      "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
      "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
      "context": {
          "globalaccount_id": "g-account-id",
			"user_id": "jack.anvil@email.com"
      },
		"parameters": {
		}
  }`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// then
	runtime := suite.GetRuntimeResourceByInstanceID(id)

	assert.Equal(t, []string{"john.smith@email.com"}, runtime.Spec.Security.Administrators)

}

func TestUpdateDefaultAdminNotChangedWithCustomOIDC(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", id),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster",
				"oidc": {
					"clientID": "id-ooo",
					"issuerURL": "https://issuer.url.com"
				}
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
			"user_id": "jack.anvil@email.com"
       },
		"parameters": {
		}
   }`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	runtime := suite.GetRuntimeResourceByInstanceID(id)
	oidc := runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig
	assert.Equal(t, "id-ooo", *(*oidc)[0].ClientID)
	assert.Equal(t, []string{"RS256"}, (*oidc)[0].SigningAlgs)
	assert.Equal(t, "https://issuer.url.com", *(*oidc)[0].IssuerURL)
	assert.Equal(t, "groups", *(*oidc)[0].GroupsClaim)
	assert.Equal(t, "sub", *(*oidc)[0].UsernameClaim)
	assert.Equal(t, "-", *(*oidc)[0].UsernamePrefix)
	assert.Equal(t, []string{"john.smith@email.com"}, runtime.Spec.Security.Administrators)
}

func TestUpdateDefaultAdminNotChangedWithOIDCUpdate(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", id),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
			"user_id": "jack.anvil@email.com"
       },
		"parameters": {
			"oidc": {
				"clientID": "id-ooo",
				"signingAlgs": ["RS384"],
				"issuerURL": "https://issuer.url.com",
				"groupsClaim": "new-groups-claim",
				"usernameClaim": "new-username-claim",
				"usernamePrefix": "->"
			}
		}
   }`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)

	// when
	upgradeOperationID := suite.DecodeOperationID(resp)
	assert.NotEmpty(t, upgradeOperationID)

	// then
	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
	runtime := suite.GetRuntimeResourceByInstanceID(id)
	oidc := runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig
	assert.Equal(t, "id-ooo", *(*oidc)[0].ClientID)
	assert.Equal(t, []string{"RS384"}, (*oidc)[0].SigningAlgs)
	assert.Equal(t, "https://issuer.url.com", *(*oidc)[0].IssuerURL)
	assert.Equal(t, "new-groups-claim", *(*oidc)[0].GroupsClaim)
	assert.Equal(t, "new-username-claim", *(*oidc)[0].UsernameClaim)
	assert.Equal(t, "->", *(*oidc)[0].UsernamePrefix)
	assert.Equal(t, []string{"john.smith@email.com"}, runtime.Spec.Security.Administrators)
}

func TestUpdateDefaultAdminOverwritten(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()
	expectedAdmins := []string{"newAdmin1@kyma.cx", "newAdmin2@kyma.cx"}

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", id),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
			"user_id": "jack.anvil@email.com"
       },
		"parameters": {
			"administrators":["newAdmin1@kyma.cx", "newAdmin2@kyma.cx"]
		}
   }`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID = suite.DecodeOperationID(resp)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// then
	runtime := suite.GetRuntimeResourceByInstanceID(id)
	assert.Equal(t, expectedAdmins, runtime.Spec.Security.Administrators)
	suite.AssertInstanceRuntimeAdmins(id, expectedAdmins)
}

func TestUpdateCustomAdminsNotChanged(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()
	expectedAdmins := []string{"newAdmin1@kyma.cx", "newAdmin2@kyma.cx"}

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", id),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				 "user_id": "john.smith@email.com"
			 },
			"parameters": {
				"name": "testing-cluster",
				"administrators":["newAdmin1@kyma.cx", "newAdmin2@kyma.cx"]
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	r := suite.GetRuntimeResourceByInstanceID(id)

	fmt.Println("Runtime: ", r.Spec.Security.Administrators)
	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "jack.anvil@email.com"
       },
		"parameters": {
		}
   }`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// then
	runtime := suite.GetRuntimeResourceByInstanceID(id)
	oidc := runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig
	assert.Equal(t, "client-id-oidc", *(*oidc)[0].ClientID)
	assert.Equal(t, []string{"RS256"}, (*oidc)[0].SigningAlgs)
	assert.Equal(t, "https://issuer.url", *(*oidc)[0].IssuerURL)
	assert.Equal(t, "groups", *(*oidc)[0].GroupsClaim)
	assert.Equal(t, "sub", *(*oidc)[0].UsernameClaim)
	assert.Equal(t, "-", *(*oidc)[0].UsernamePrefix)
	assert.Equal(t, expectedAdmins, runtime.Spec.Security.Administrators)
	suite.AssertInstanceRuntimeAdmins(id, expectedAdmins)
}

func TestUpdateCustomAdminsNotChangedWithOIDCUpdate(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()
	expectedAdmins := []string{"newAdmin1@kyma.cx", "newAdmin2@kyma.cx"}

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", id),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster",
				"administrators":["newAdmin1@kyma.cx", "newAdmin2@kyma.cx"]
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id"
       },
		"parameters": {
			"oidc": {
				"clientID": "id-ooo",
				"signingAlgs": ["ES256"],
				"issuerURL": "https://newissuer.url.com"
			}
		}
   }`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)

	// when
	upgradeOperationID := suite.DecodeOperationID(resp)
	assert.NotEmpty(t, upgradeOperationID)

	// then
	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
	runtime := suite.GetRuntimeResourceByInstanceID(id)
	oidc := runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig
	assert.Equal(t, "id-ooo", *(*oidc)[0].ClientID)
	assert.Equal(t, []string{"ES256"}, (*oidc)[0].SigningAlgs)
	assert.Equal(t, "https://newissuer.url.com", *(*oidc)[0].IssuerURL)
	assert.Equal(t, "groups", *(*oidc)[0].GroupsClaim)
	assert.Equal(t, "sub", *(*oidc)[0].UsernameClaim)
	assert.Equal(t, "-", *(*oidc)[0].UsernamePrefix)
	assert.Equal(t, expectedAdmins, runtime.Spec.Security.Administrators)

	suite.AssertInstanceRuntimeAdmins(id, expectedAdmins)
}

func TestUpdateCustomAdminsOverwritten(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()
	expectedAdmins := []string{"newAdmin3@kyma.cx", "newAdmin4@kyma.cx"}

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", id),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				 "subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster",
				"administrators":["newAdmin1@kyma.cx", "newAdmin2@kyma.cx"]
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "jack.anvil@email.com"
       },
		"parameters": {
			"administrators":["newAdmin3@kyma.cx", "newAdmin4@kyma.cx"]
		}
   }`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)

	// when
	upgradeOperationID := suite.DecodeOperationID(resp)
	assert.NotEmpty(t, upgradeOperationID)

	// then
	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)

	runtime := suite.GetRuntimeResourceByInstanceID(id)
	oidc := runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig
	assert.Equal(t, "client-id-oidc", *(*oidc)[0].ClientID)
	assert.Equal(t, []string{"RS256"}, (*oidc)[0].SigningAlgs)
	assert.Equal(t, "https://issuer.url", *(*oidc)[0].IssuerURL)
	assert.Equal(t, "groups", *(*oidc)[0].GroupsClaim)
	assert.Equal(t, "sub", *(*oidc)[0].UsernameClaim)
	assert.Equal(t, "-", *(*oidc)[0].UsernamePrefix)
	assert.Equal(t, expectedAdmins, runtime.Spec.Security.Administrators)

	suite.AssertInstanceRuntimeAdmins(id, expectedAdmins)
}

func TestUpdateCustomAdminsOverwrittenWithOIDCUpdate(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()
	expectedAdmins := []string{"newAdmin3@kyma.cx", "newAdmin4@kyma.cx"}

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", id),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster",
				"administrators":["newAdmin1@kyma.cx", "newAdmin2@kyma.cx"]
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com"
       },
		"parameters": {
			"oidc": {
				"clientID": "id-ooo",
				"signingAlgs": ["ES384"],
				"issuerURL": "https://issuer.url.com",
				"groupsClaim": "new-groups-claim"
			},
			"administrators":["newAdmin3@kyma.cx", "newAdmin4@kyma.cx"]
		}
   }`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)

	// when
	upgradeOperationID := suite.DecodeOperationID(resp)

	// then
	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
	runtime := suite.GetRuntimeResourceByInstanceID(id)
	oidc := runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig
	assert.Equal(t, "id-ooo", *(*oidc)[0].ClientID)
	assert.Equal(t, []string{"ES384"}, (*oidc)[0].SigningAlgs)
	assert.Equal(t, "https://issuer.url.com", *(*oidc)[0].IssuerURL)
	assert.Equal(t, "new-groups-claim", *(*oidc)[0].GroupsClaim)
	assert.Equal(t, "sub", *(*oidc)[0].UsernameClaim)
	assert.Equal(t, "-", *(*oidc)[0].UsernamePrefix)
	assert.Equal(t, expectedAdmins, runtime.Spec.Security.Administrators)

	suite.AssertInstanceRuntimeAdmins(id, expectedAdmins)
}

func TestUpdateCustomAdminsOverwrittenTwice(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()
	expectedAdmins1 := []string{"newAdmin3@kyma.cx", "newAdmin4@kyma.cx"}
	expectedAdmins2 := []string{"newAdmin5@kyma.cx", "newAdmin6@kyma.cx"}

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", id),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster",
				"administrators":["newAdmin1@kyma.cx", "newAdmin2@kyma.cx"]
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "jack.anvil@email.com"
       },
		"parameters": {
			"administrators":["newAdmin3@kyma.cx", "newAdmin4@kyma.cx"]
		}
   }`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)

	// when
	upgradeOperationID := suite.DecodeOperationID(resp)
	assert.NotEmpty(t, upgradeOperationID)

	// then
	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)

	runtime := suite.GetRuntimeResourceByInstanceID(id)
	assert.Equal(t, expectedAdmins1, runtime.Spec.Security.Administrators)

	suite.AssertInstanceRuntimeAdmins(id, expectedAdmins1)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id"
       },
		"parameters": {
			"oidc": {
				"clientID": "id-ooo",
				"signingAlgs": ["PS256"],
				"issuerURL": "https://newissuer.url.com",
				"usernamePrefix": "->"
			},
			"administrators":["newAdmin5@kyma.cx", "newAdmin6@kyma.cx"]
		}
   }`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)

	// when
	upgradeOperationID = suite.DecodeOperationID(resp)
	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)

	runtime = suite.GetRuntimeResourceByInstanceID(id)
	assert.Equal(t, expectedAdmins2, runtime.Spec.Security.Administrators)
	suite.AssertInstanceRuntimeAdmins(id, expectedAdmins2)
}

func TestUpdateAutoscalerParams(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", id), `
{
	"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
	"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
	"context": {
		"sm_operator_credentials": {
			"clientid": "cid",
			"clientsecret": "cs",
			"url": "url",
			"sm_url": "sm_url"
		},
		"globalaccount_id": "g-account-id",
		"subaccount_id": "sub-id",
		"user_id": "john.smith@email.com"
	},
	"parameters": {
		"region":"eu-central-1",
		"name": "testing-cluster",
		"autoScalerMin":5,
		"autoScalerMax":7,
		"maxSurge":3,
		"maxUnavailable":4
	}
}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id), `
{
	"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
	"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
	"context": {
		"globalaccount_id": "g-account-id",
		"user_id": "jack.anvil@email.com"
	},
	"parameters": {
		"autoScalerMin":15,
		"autoScalerMax":25,
		"maxSurge":10,
		"maxUnavailable":7
	}
}`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)

	// when
	upgradeOperationID := suite.DecodeOperationID(resp)
	assert.NotEmpty(t, upgradeOperationID)

	min, max, surge, unav := 15, 25, 10, 7
	// then
	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
	runtime := suite.GetRuntimeResourceByInstanceID(id)
	assert.True(t, runtime.Spec.Security.Networking.Filter.Egress.Enabled)
	assert.Equal(t, min, int(runtime.Spec.Shoot.Provider.Workers[0].Minimum))
	assert.Equal(t, max, int(runtime.Spec.Shoot.Provider.Workers[0].Maximum))
	assert.Equal(t, surge, runtime.Spec.Shoot.Provider.Workers[0].MaxSurge.IntValue())
	assert.Equal(t, unav, runtime.Spec.Shoot.Provider.Workers[0].MaxUnavailable.IntValue())

	assert.Equal(t, imv1.OIDCConfig{
		OIDCConfig: gardener.OIDCConfig{
			ClientID:       ptr.String("client-id-oidc"),
			GroupsClaim:    ptr.String("groups"),
			IssuerURL:      ptr.String("https://issuer.url"),
			SigningAlgs:    []string{"RS256"},
			UsernameClaim:  ptr.String("sub"),
			UsernamePrefix: ptr.String("-"),
			GroupsPrefix:   ptr.String("-"),
		},
	}, (*runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig)[0])

	assert.Equal(t, []string{"john.smith@email.com"}, runtime.Spec.Security.Administrators)
}

func TestUpdateAutoscalerWrongParams(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", id), `
{
	"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
	"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
	"context": {
		"sm_operator_credentials": {
			"clientid": "cid",
			"clientsecret": "cs",
			"url": "url",
			"sm_url": "sm_url"
		},
		"globalaccount_id": "g-account-id",
		"subaccount_id": "sub-id",
		"user_id": "john.smith@email.com"
	},
	"parameters": {
		"region":"eu-central-1",
		"name": "testing-cluster",
		"autoScalerMin":5,
		"autoScalerMax":7,
		"maxSurge":3,
		"maxUnavailable":4
	}
}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	assert.NotEmpty(t, opID)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id), `
{
	"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
	"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
	"context": {
		"globalaccount_id": "g-account-id",
		"user_id": "jack.anvil@email.com"
	},
	"parameters": {
		"autoScalerMin":26,
		"autoScalerMax":25,
		"maxSurge":10,
		"maxUnavailable":7
	}
}`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestUpdateAutoscalerPartialSequence(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", id), `
{
	"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
	"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
	"context": {
		"sm_operator_credentials": {
			"clientid": "cid",
			"clientsecret": "cs",
			"url": "url",
			"sm_url": "sm_url"
		},
		"globalaccount_id": "g-account-id",
		"subaccount_id": "sub-id",
		"user_id": "john.smith@email.com"
	},
	"parameters": {
		"region":"eu-central-1",
		"name": "testing-cluster"
	}
}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when autoScalerMin is updated with value greater than autoScalerMax
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id), `
{
	"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
	"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
	"context": {
		"globalaccount_id": "g-account-id",
		"user_id": "jack.anvil@email.com"
	},
	"parameters": {
		"autoScalerMin":25
	}
}`)
	defer func() { _ = resp.Body.Close() }()

	// then
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id), `
{
	"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
	"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
	"context": {
		"globalaccount_id": "g-account-id",
		"user_id": "jack.anvil@email.com"
	},
	"parameters": {
		"autoScalerMax":15
	}
}`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	upgradeOperationID := suite.DecodeOperationID(resp)
	assert.NotEmpty(t, upgradeOperationID)

	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)

	runtime := suite.GetRuntimeResourceByInstanceID(id)
	assert.Equal(t, []string{"john.smith@email.com"}, runtime.Spec.Security.Administrators)
	assert.Equal(t, 15, int(runtime.Spec.Shoot.Provider.Workers[0].Maximum))

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id), `
{
	"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
	"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
	"context": {
		"globalaccount_id": "g-account-id",
		"user_id": "jack.anvil@email.com"
	},
	"parameters": {
		"autoScalerMin":14
	}
}`)
	defer func() { _ = resp.Body.Close() }()

	// then
	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	upgradeOperationID = suite.DecodeOperationID(resp)
	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
	runtime = suite.GetRuntimeResourceByInstanceID(id)
	assert.Equal(t, 14, int(runtime.Spec.Shoot.Provider.Workers[0].Minimum))

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id), `
{
	"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
	"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
	"context": {
		"globalaccount_id": "g-account-id",
		"user_id": "jack.anvil@email.com"
	},
	"parameters": {
		"autoScalerMin":16
	}
}`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestUpdateWhenBothErsContextAndUpdateParametersProvided(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()

	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster",
				"oidc": {
					"clientID": "id-ooo",
					"signingAlgs": ["RS256"],
					"issuerURL": "https://issuer.url.com"
				}
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	suite.Log("*** Suspension ***")

	// when
	// Process Suspension
	// OSB context update (suspension)
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       "plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
       "context": {
           "globalaccount_id": "g-account-id",
           "user_id": "john.smith@email.com",
           "active": false
       },
       "parameters": {
			"name": "testing-cluster"
		}
   }`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	suspensionID := suite.WaitForLastOperation(iid, domain.InProgress)
	suite.FinishDeprovisioningOperationByKIM(suspensionID)

	suite.WaitForLastOperation(iid, domain.Succeeded)

	// THEN
	lastOp, err := suite.db.Operations().GetLastOperation(iid)
	require.NoError(t, err)
	assert.Equal(t, internal.OperationTypeDeprovision, lastOp.Type, "last operation should be type deprovision")

	allOps, err := suite.db.Operations().ListOperationsByInstanceID(iid)
	require.NoError(t, err)
	var updateOps []internal.Operation
	for _, op := range allOps {
		if op.Type == internal.OperationTypeUpdate {
			updateOps = append(updateOps, op)
		}
	}
	assert.Len(t, updateOps, 0, "should not create any update operations")
}

func TestUpdateMachineType(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := "InstanceID-machineType"

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", id), `
{
	"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
	"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
	"context": {
		"globalaccount_id": "g-account-id",
		"subaccount_id": "sub-id",
		"user_id": "john.smith@email.com"
	},
	"parameters": {
		"name": "testing-cluster"
	}
}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)
	_, err := suite.db.Instances().GetByID(id)
	assert.NoError(t, err, "instance after provisioning")

	// when patch to change machine type

	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id), `
{
	"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
	"context": {
		"globalaccount_id": "g-account-id",
		"user_id": "john.smith@email.com"
	},
	"parameters": {
		"machineType":"m5.2xlarge"
	}
}`)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOperationID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOperationID, domain.Succeeded)

	runtime := suite.GetRuntimeResourceByInstanceID(id)
	assert.Equal(t, "m5.2xlarge", runtime.Spec.Shoot.Provider.Workers[0].Machine.Type)

}
func TestUpdateNetworkFilterForExternal(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
					"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
					"context": {
						"sm_operator_credentials": {
							"clientid": "testClientID",
							"clientsecret": "testClientSecret",
							"sm_url": "https://service-manager.kyma.com",
							"url": "https://test.auth.com",
							"xsappname": "testXsappname"
						},
						"license_type": "CUSTOMER",
						"globalaccount_id": "g-account-id",
						"subaccount_id": "sub-id",
						"user_id": "john.smith@email.com"
					},
					"parameters": {
						"name": "testing-cluster"
					}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)
	instance := suite.GetInstance(id)

	// then

	suite.AssertNetworkFiltering(instance.InstanceID, false, false)
	assert.Equal(suite.t, "CUSTOMER", *instance.Parameters.ErsContext.LicenseType)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id), `
		{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com",
				"sm_operator_credentials": {
					"clientid": "testClientID",
					"clientsecret": "testClientSecret",
					"sm_url": "https://service-manager.kyma.com",
					"url": "https://test.auth.com",
					"xsappname": "testXsappname"
				}
			},
			"parameters": {
				"name": "testing-cluster"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	// then — the request carries sm_operator_credentials, so an operation is created (202)
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	suite.AssertNetworkFiltering(instance.InstanceID, false, false)
	instance2 := suite.GetInstance(id)
	assert.Equal(suite.t, "CUSTOMER", *instance2.Parameters.ErsContext.LicenseType)
}

func TestUpdateNetworkFilterForInternal(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
					"context": {
						"sm_operator_credentials": {
							"clientid": "testClientID",
							"clientsecret": "testClientSecret",
							"sm_url": "https://service-manager.kyma.com",
							"url": "https://test.auth.com",
							"xsappname": "testXsappname"
						},
						"license_type": "NON-CUSTOMER",
						"globalaccount_id": "g-account-id",
						"subaccount_id": "sub-id",
						"user_id": "john.smith@email.com"
					},
					"parameters": {
						"name": "testing-cluster",
						"region": "eu-central-1"
					}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)
	instance := suite.GetInstance(id)

	// then

	suite.AssertNetworkFiltering(instance.InstanceID, true, false)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id), `
		{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com",
				"sm_operator_credentials": {
					"clientid": "testClientID",
					"clientsecret": "testClientSecret",
					"sm_url": "https://service-manager.kyma.com",
					"url": "https://test.auth.com",
					"xsappname": "testXsappname"
				}
			},
			"parameters": {
				"name": "testing-cluster",
				"ingressFiltering": true
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	// then
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOperationID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOperationID, domain.Succeeded)
	updateOp, _ := suite.db.Operations().GetOperationByID(updateOperationID)
	assert.NotNil(suite.t, updateOp.ProvisioningParameters.ErsContext.LicenseType)
	suite.AssertNetworkFiltering(instance.InstanceID, true, true)
	// check if updated parameters is populated to provisioning parameters - so it will be reflected in get instance response
	instanceUpdated := suite.GetInstance(id)
	assert.True(suite.t, *instanceUpdated.Parameters.Parameters.IngressFiltering)
}

func TestUpdateNetworkFilterForExternal_WithIngressForExternal(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
					"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
					"context": {
						"sm_operator_credentials": {
							"clientid": "testClientID",
							"clientsecret": "testClientSecret",
							"sm_url": "https://service-manager.kyma.com",
							"url": "https://test.auth.com",
							"xsappname": "testXsappname"
						},
						"license_type": "CUSTOMER",
						"globalaccount_id": "g-account-id",
						"subaccount_id": "sub-id",
						"user_id": "john.smith@email.com"
					},
					"parameters": {
						"name": "testing-cluster"
					}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)
	instance := suite.GetInstance(id)

	// then

	suite.AssertNetworkFiltering(instance.InstanceID, false, false)
	assert.Equal(suite.t, "CUSTOMER", *instance.Parameters.ErsContext.LicenseType)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id), `
		{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com",
				"sm_operator_credentials": {
					"clientid": "testClientID",
					"clientsecret": "testClientSecret",
					"sm_url": "https://service-manager.kyma.com",
					"url": "https://test.auth.com",
					"xsappname": "testXsappname"
				}
			},
			"parameters": {
				"name": "testing-cluster",
				"ingressFiltering": true
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, resp.StatusCode, http.StatusBadRequest)
	parsedResponse := suite.ReadResponse(resp)
	assert.Contains(t, string(parsedResponse), "ingress filtering option is not available")
}

func TestUpdateStoreNetworkFilterAndUpdate(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "testClientID",
					"clientsecret": "testClientSecret",
					"sm_url": "https://service-manager.kyma.com",
					"url": "https://test.auth.com",
					"xsappname": "testXsappname2"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)
	instance := suite.GetInstance(id)

	// then
	suite.AssertNetworkFiltering(instance.InstanceID, true, false)
	assert.Nil(suite.t, instance.Parameters.ErsContext.LicenseType)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id), `
		{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com",
				"sm_operator_credentials": {
					"clientid": "testClientID",
					"clientsecret": "testClientSecret",
					"sm_url": "https://service-manager.kyma.com",
					"url": "https://test.auth.com",
					"xsappname": "testXsappname"
				},
				"license_type": "CUSTOMER"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOperationID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOperationID, domain.Succeeded)

	//then
	instance2 := suite.GetInstance(id)
	// license_type should be stored in the instance table for ERS context and future upgrades
	suite.AssertNetworkFiltering(instance.InstanceID, false, false)
	assert.Equal(suite.t, "CUSTOMER", *instance2.Parameters.ErsContext.LicenseType)
}

func TestMultipleUpdateNetworkFilterPersisted(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	id := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "testClientID",
					"clientsecret": "testClientSecret",
					"sm_url": "https://service-manager.kyma.com",
					"url": "https://test.auth.com",
					"xsappname": "testXsappname2"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)
	instance := suite.GetInstance(id)

	// then
	suite.AssertNetworkFiltering(instance.InstanceID, true, false)
	assert.Nil(suite.t, instance.Parameters.ErsContext.LicenseType)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"context": {
				"license_type": "CUSTOMER"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOperationID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOperationID, domain.Succeeded)
	instance2 := suite.GetInstance(id)
	assert.Equal(suite.t, "CUSTOMER", *instance2.Parameters.ErsContext.LicenseType)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", id),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"context":{},
			"parameters":{
			    "name":"instance",
			    "administrators":["xyz@sap.com", "xyz@gmail.com", "xyz@abc.com"]
			}
		}`)
	defer func() { _ = resp.Body.Close() }()

	// then
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOperation2ID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOperation2ID, domain.Succeeded)
	instance3 := suite.GetInstance(id)
	assert.Equal(suite.t, "CUSTOMER", *instance3.Parameters.ErsContext.LicenseType)
	// we do not support updating network filtering accordingly when the license type is changed
	suite.AssertNetworkFiltering(instance.InstanceID, false, false)
}

func TestUpdateOnlyErsContextForExpiredInstance(t *testing.T) {
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	response := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster"
			}
		}`)
	defer func() { _ = response.Body.Close() }()
	opID := suite.DecodeOperationID(response)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	response = suite.CallAPI(http.MethodPut, fmt.Sprintf("expire/service_instance/%s", iid), "")
	assert.Equal(t, http.StatusAccepted, response.StatusCode)

	response = suite.CallAPI("PATCH", fmt.Sprintf("oauth/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
		"context": {
			"globalaccount_id": "g-account-id-new"
		}
	}`)
	defer func() { _ = response.Body.Close() }()
	assert.Equal(t, http.StatusOK, response.StatusCode)
}

func TestUpdateParamsForExpiredInstance(t *testing.T) {
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	response := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster"
			}
		}`)
	defer func() { _ = response.Body.Close() }()
	opID := suite.DecodeOperationID(response)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	response = suite.CallAPI(http.MethodPut, fmt.Sprintf("expire/service_instance/%s", iid), "")
	assert.Equal(t, http.StatusAccepted, response.StatusCode)

	response = suite.CallAPI("PATCH", fmt.Sprintf("oauth/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"parameters":{
					"administrators":["xyz@sap.com", "xyz@gmail.com", "xyz@abc.com"]
				}
			}`)
	defer func() { _ = response.Body.Close() }()
	assert.Equal(t, http.StatusInternalServerError, response.StatusCode)
}

func TestUpdateErsContextAndParamsForExpiredInstance(t *testing.T) {
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()
	response := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "cs",
					"url": "url",
					"sm_url": "sm_url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster"
			}
		}`)
	defer func() { _ = response.Body.Close() }()
	opID := suite.DecodeOperationID(response)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	response = suite.CallAPI(http.MethodPut, fmt.Sprintf("expire/service_instance/%s", iid), "")
	assert.Equal(t, http.StatusAccepted, response.StatusCode)

	response = suite.CallAPI("PATCH", fmt.Sprintf("oauth/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",	
				"parameters": {
					"administrators":["xyz2@sap.com", "xyz2@gmail.com", "xyz2@abc.com"]
				},
				"context": {
					"license_type": "CUSTOMER"
				}
		}`)
	defer func() { _ = response.Body.Close() }()
	assert.Equal(t, http.StatusBadRequest, response.StatusCode)
}

func TestUpdateAdditionalWorkerNodePools(t *testing.T) {
	t.Run("should add additional worker node pools", func(t *testing.T) {
		// given
		cfg := fixConfig()

		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "g-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "eu-central-1"
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "name-1",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "name-2",
									"machineType": "m5.large",
									"haZones": false,
									"autoScalerMin": 4,
									"autoScalerMax": 21
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		// then
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 2)
		suite.assertAdditionalWorkerIsCreated(t, runtime.Spec.Shoot.Provider, "name-1", "m6i.large", 3, 20, 3)
		suite.assertAdditionalWorkerIsCreated(t, runtime.Spec.Shoot.Provider, "name-2", "m5.large", 4, 21, 1)
	})

	t.Run("should replace additional worker node pools", func(t *testing.T) {
		// given
		cfg := fixConfig()

		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "g-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "eu-central-1",
							"additionalWorkerNodePools": [
								{
									"name": "name-1",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "name-2",
									"machineType": "m5.large",
									"haZones": true,
									"autoScalerMin": 4,
									"autoScalerMax": 21
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		// then
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 1)
		suite.assertAdditionalWorkerIsCreated(t, runtime.Spec.Shoot.Provider, "name-2", "m5.large", 4, 21, 3)
	})

	t.Run("should remove additional worker node pools when list is empty", func(t *testing.T) {
		// given
		cfg := fixConfig()

		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "g-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "eu-central-1",
							"additionalWorkerNodePools": [
								{
									"name": "name-1",
									"machineType": "m6i.large",
									"haZones": false,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "name-2",
									"machineType": "m5.large",
									"haZones": false,
									"autoScalerMin": 4,
									"autoScalerMax": 21
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": []
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		// then
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 0)
	})

	t.Run("updated additional worker node pool should have the same zones", func(t *testing.T) {
		// given
		cfg := fixConfig()

		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "g-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "eu-central-1",
							"additionalWorkerNodePools": [
								{
									"name": "worker-1",
									"machineType": "m6i.large",
									"haZones": false,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "worker-2",
									"machineType": "m6i.large",
									"haZones": false,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "worker-3",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "worker-4",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		worker1Zones := (*runtime.Spec.Shoot.Provider.AdditionalWorkers)[0].Zones
		worker2Zones := (*runtime.Spec.Shoot.Provider.AdditionalWorkers)[1].Zones
		worker3Zones := (*runtime.Spec.Shoot.Provider.AdditionalWorkers)[2].Zones
		worker4Zones := (*runtime.Spec.Shoot.Provider.AdditionalWorkers)[3].Zones

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "worker-1",
									"machineType": "m6i.large",
									"haZones": false,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "worker-2",
									"machineType": "m6i.large",
									"haZones": false,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "worker-3",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "worker-4",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		updatedRuntime := suite.GetRuntimeResourceByInstanceID(iid)
		updatedWorker1Zones := (*updatedRuntime.Spec.Shoot.Provider.AdditionalWorkers)[0].Zones
		updatedWorker2Zones := (*updatedRuntime.Spec.Shoot.Provider.AdditionalWorkers)[1].Zones
		updatedWorker3Zones := (*updatedRuntime.Spec.Shoot.Provider.AdditionalWorkers)[2].Zones
		updatedWorker4Zones := (*updatedRuntime.Spec.Shoot.Provider.AdditionalWorkers)[3].Zones

		// then
		assert.Equal(t, worker1Zones, updatedWorker1Zones)
		assert.Equal(t, worker2Zones, updatedWorker2Zones)
		assert.Equal(t, worker3Zones, updatedWorker3Zones)
		assert.Equal(t, worker4Zones, updatedWorker4Zones)
	})

	t.Run("should add additional worker node pools with zones from zone mapping", func(t *testing.T) {
		// given
		cfg := fixConfig()

		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "g-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "us-east-1"
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "name-1",
									"machineType": "c7i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "name-2",
									"machineType": "g6.xlarge",
									"haZones": false,
									"autoScalerMin": 1,
									"autoScalerMax": 1
								},
								{
									"name": "name-3",
									"machineType": "g4dn.xlarge",
									"haZones": false,
									"autoScalerMin": 1,
									"autoScalerMax": 1
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		// then
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 3)
		suite.assertAdditionalWorkerZones(t, runtime.Spec.Shoot.Provider, "name-1", 3, "us-east-1w", "us-east-1x", "us-east-1y", "us-east-1z")
		suite.assertAdditionalWorkerZones(t, runtime.Spec.Shoot.Provider, "name-2", 1, "us-east-1x", "us-east-1y")
		suite.assertAdditionalWorkerZones(t, runtime.Spec.Shoot.Provider, "name-3", 1, "us-east-1x")
	})

	t.Run("should update machine type in the additional worker node pool", func(t *testing.T) {
		// given
		cfg := fixConfig()

		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "g-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "us-east-1",
                            "additionalWorkerNodePools": [
								{
									"name": "name-11",
									"machineType": "m5.large",
									"haZones": false,
									"autoScalerMin": 4,
									"autoScalerMax": 21
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)

		// update machine type of the additional worker node pool
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "name-11",
									"machineType": "m5.xlarge",
									"haZones": false,
									"autoScalerMin": 4,
									"autoScalerMax": 21
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		// then
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 1)
		suite.assertAdditionalWorkerIsCreated(t, runtime.Spec.Shoot.Provider, "name-11", "m5.xlarge", 4, 21, 1)

		// try to update with an additional machine type g6.xlarge
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "name-11",
									"machineType": "g6.xlarge",
									"haZones": false,
									"autoScalerMin": 4,
									"autoScalerMax": 21
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("should not update additional worker node pool when initial machine type is not a regular one", func(t *testing.T) {
		// given
		cfg := fixConfig()

		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "g-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "us-east-1",
                            "additionalWorkerNodePools": [
								{
									"name": "name-11",
									"machineType": "g6.xlarge",
									"haZones": false,
									"autoScalerMin": 4,
									"autoScalerMax": 21
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)

		// try to update with a regular machine type m5.large
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "name-11",
									"machineType": "m5.large",
									"haZones": false,
									"autoScalerMin": 4,
									"autoScalerMax": 21
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("should update additional worker node pool when initial machine type is a regular one", func(t *testing.T) {
		// given
		cfg := fixConfig()

		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "g-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "us-east-1",
                            "additionalWorkerNodePools": [
								{
									"name": "name-11",
									"machineType": "m5.xlarge",
									"haZones": true,
									"autoScalerMin": 4,
									"autoScalerMax": 21
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)

		// try to update with a regular machine type m5.large
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "name-11",
									"machineType": "m5.large",
									"haZones": true,
									"autoScalerMin": 4,
									"autoScalerMax": 21
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	})

	t.Run("should add additional worker node pool with taints via update", func(t *testing.T) {
		// given
		cfg := fixConfig()

		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "g-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "eu-central-1"
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)

		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)
		runtimeAfterProvisioning := suite.GetRuntimeResourceByInstanceID(iid)
		assert.True(t, runtimeAfterProvisioning.Spec.Shoot.Provider.AdditionalWorkers == nil || len(*runtimeAfterProvisioning.Spec.Shoot.Provider.AdditionalWorkers) == 0)

		// when
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "tainted-pool",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20,
									"taints": [
										{"key": "gpu", "value": "true", "effect": "NoSchedule"},
										{"key": "dedicated", "value": "ml", "effect": "PreferNoSchedule"}
									]
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		// then
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 1)
		suite.assertAdditionalWorkerIsCreated(t, runtime.Spec.Shoot.Provider, "tainted-pool", "m6i.large", 3, 20, 3)
		suite.assertAdditionalWorkerTaints(t, runtime.Spec.Shoot.Provider, "tainted-pool", []corev1.Taint{
			{Key: "gpu", Value: "true", Effect: corev1.TaintEffectNoSchedule},
			{Key: "dedicated", Value: "ml", Effect: corev1.TaintEffectPreferNoSchedule},
		})
	})

	t.Run("should update taints on existing additional worker node pool", func(t *testing.T) {
		// given
		cfg := fixConfig()

		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "g-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "eu-central-1",
							"additionalWorkerNodePools": [
								{
									"name": "tainted-pool",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20,
									"taints": [
										{"key": "gpu", "value": "true", "effect": "NoSchedule"}
									]
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)
		runtimeAfterProvisioning := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtimeAfterProvisioning.Spec.Shoot.Provider.AdditionalWorkers, 1)
		suite.assertAdditionalWorkerTaints(t, runtimeAfterProvisioning.Spec.Shoot.Provider, "tainted-pool", []corev1.Taint{
			{Key: "gpu", Value: "true", Effect: corev1.TaintEffectNoSchedule},
		})

		// when - update taint
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "tainted-pool",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20,
									"taints": [
										{"key": "gpu", "value": "false", "effect": "NoExecute"}
									]
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)

		upgradeOperationID := suite.DecodeOperationID(resp)

		// then
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 1)
		suite.assertAdditionalWorkerTaints(t, runtime.Spec.Shoot.Provider, "tainted-pool", []corev1.Taint{
			{Key: "gpu", Value: "false", Effect: corev1.TaintEffectNoExecute},
		})
	})

	t.Run("should remove taints from additional worker node pool", func(t *testing.T) {
		// given
		cfg := fixConfig()

		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "g-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "eu-central-1",
							"additionalWorkerNodePools": [
								{
									"name": "tainted-pool",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20,
									"taints": [
										{"key": "gpu", "value": "true", "effect": "NoSchedule"}
									]
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)

		// when - remove taints
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "tainted-pool",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20,
									"taints": []
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		// then
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 1)
		suite.assertAdditionalWorkerTaints(t, runtime.Spec.Shoot.Provider, "tainted-pool", []corev1.Taint{})
	})

	t.Run("should keep no taints when explicitly updating empty taints on pool without taints", func(t *testing.T) {
		// given
		cfg := fixConfig()

		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				"context": {
					"globalaccount_id": "g-account-id",
					"subaccount_id": "sub-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"name": "testing-cluster",
					"region": "eu-central-1",
					"additionalWorkerNodePools": [
						{
							"name": "tainted-pool",
							"machineType": "m6i.large",
							"haZones": true,
							"autoScalerMin": 3,
							"autoScalerMax": 20
						}
					]
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)

		runtimeAfterProvisioning := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtimeAfterProvisioning.Spec.Shoot.Provider.AdditionalWorkers, 1)
		suite.assertAdditionalWorkerTaints(t, runtimeAfterProvisioning.Spec.Shoot.Provider, "tainted-pool", []corev1.Taint{})

		// when - explicit empty taints on already empty taints
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				"context": {
					"globalaccount_id": "g-account-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"additionalWorkerNodePools": [
						{
							"name": "tainted-pool",
							"machineType": "m6i.large",
							"haZones": true,
							"autoScalerMin": 3,
							"autoScalerMax": 20,
							"taints": []
						}
					]
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Contains(t, []int{http.StatusOK, http.StatusAccepted}, resp.StatusCode)
		if resp.StatusCode == http.StatusAccepted {
			upgradeOperationID := suite.DecodeOperationID(resp)
			suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		}

		// then
		runtimeAfterUpdate := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtimeAfterUpdate.Spec.Shoot.Provider.AdditionalWorkers, 1)
		suite.assertAdditionalWorkerTaints(t, runtimeAfterUpdate.Spec.Shoot.Provider, "tainted-pool", []corev1.Taint{})
	})

	t.Run("should add additional worker node pool with taint without value", func(t *testing.T) {
		// given
		cfg := fixConfig()

		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "g-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "eu-central-1"
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "tainted-pool",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20,
									"taints": [
										{"key": "dedicated", "effect": "NoSchedule"}
									]
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		// then
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 1)
		suite.assertAdditionalWorkerTaints(t, runtime.Spec.Shoot.Provider, "tainted-pool", []corev1.Taint{
			{Key: "dedicated", Value: "", Effect: corev1.TaintEffectNoSchedule},
		})
	})

	t.Run("should add additional worker node pool with labels and annotations via update", func(t *testing.T) {
		// given
		cfg := fixConfig()
		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				"context": {
					"globalaccount_id": "g-account-id",
					"subaccount_id": "sub-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"name": "testing-cluster",
					"region": "eu-central-1"
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)
		runtimeAfterProvisioning := suite.GetRuntimeResourceByInstanceID(iid)
		assert.True(t, runtimeAfterProvisioning.Spec.Shoot.Provider.AdditionalWorkers == nil || len(*runtimeAfterProvisioning.Spec.Shoot.Provider.AdditionalWorkers) == 0)

		// when
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				"context": {
					"globalaccount_id": "g-account-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"additionalWorkerNodePools": [
						{
							"name": "labeled-pool",
							"machineType": "m6i.large",
							"haZones": true,
							"autoScalerMin": 3,
							"autoScalerMax": 20,
							"labels": {"env": "prod", "team": "platform"},
							"annotations": {"note": "test"}
						}
					]
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		// then
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 1)
		suite.assertAdditionalWorkerLabels(t, runtime.Spec.Shoot.Provider, "labeled-pool", map[string]string{"env": "prod", "team": "platform"})
		suite.assertAdditionalWorkerAnnotations(t, runtime.Spec.Shoot.Provider, "labeled-pool", map[string]string{"note": "test"})
	})

	t.Run("should update labels on existing additional worker node pool", func(t *testing.T) {
		// given
		cfg := fixConfig()
		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				"context": {
					"globalaccount_id": "g-account-id",
					"subaccount_id": "sub-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"name": "testing-cluster",
					"region": "eu-central-1",
					"additionalWorkerNodePools": [
						{
							"name": "labeled-pool",
							"machineType": "m6i.large",
							"haZones": true,
							"autoScalerMin": 3,
							"autoScalerMax": 20,
							"labels": {"env": "staging"}
						}
					]
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)
		runtimeAfterProvisioning := suite.GetRuntimeResourceByInstanceID(iid)
		suite.assertAdditionalWorkerLabels(t, runtimeAfterProvisioning.Spec.Shoot.Provider, "labeled-pool", map[string]string{"env": "staging"})

		// when - update labels
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				"context": {
					"globalaccount_id": "g-account-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"additionalWorkerNodePools": [
						{
							"name": "labeled-pool",
							"machineType": "m6i.large",
							"haZones": true,
							"autoScalerMin": 3,
							"autoScalerMax": 20,
							"labels": {"env": "prod"}
						}
					]
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		// then
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		suite.assertAdditionalWorkerLabels(t, runtime.Spec.Shoot.Provider, "labeled-pool", map[string]string{"env": "prod"})
	})

	t.Run("should replace existing worker pools when updating with a non-existing pool name", func(t *testing.T) {
		// given
		cfg := fixConfig()
		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				"context": {
					"globalaccount_id": "g-account-id",
					"subaccount_id": "sub-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"name": "testing-cluster",
					"region": "eu-central-1",
					"additionalWorkerNodePools": [
						{
							"name": "original-pool",
							"machineType": "m6i.large",
							"haZones": true,
							"autoScalerMin": 3,
							"autoScalerMax": 20,
							"labels": {"env": "staging"}
						}
					]
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)
		runtimeAfterProvisioning := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtimeAfterProvisioning.Spec.Shoot.Provider.AdditionalWorkers, 1)
		suite.assertAdditionalWorkerLabels(t, runtimeAfterProvisioning.Spec.Shoot.Provider, "original-pool", map[string]string{"env": "staging"})

		// when - update with a different pool name (full replacement)
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				"context": {
					"globalaccount_id": "g-account-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"additionalWorkerNodePools": [
						{
							"name": "new-pool",
							"machineType": "m6i.large",
							"haZones": true,
							"autoScalerMin": 3,
							"autoScalerMax": 20,
							"labels": {"env": "prod"}
						}
					]
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		// then - original-pool is gone, new-pool is present
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 1)
		suite.assertAdditionalWorkerLabels(t, runtime.Spec.Shoot.Provider, "new-pool", map[string]string{"env": "prod"})
	})

	t.Run("should handle mixed update with existing and new worker node pools with labels", func(t *testing.T) {
		// given
		cfg := fixConfig()
		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				"context": {
					"globalaccount_id": "g-account-id",
					"subaccount_id": "sub-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"name": "testing-cluster",
					"region": "eu-central-1",
					"additionalWorkerNodePools": [
						{
							"name": "pool-a",
							"machineType": "m6i.large",
							"haZones": true,
							"autoScalerMin": 3,
							"autoScalerMax": 20,
							"labels": {"env": "staging"}
						}
					]
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)
		runtimeAfterProvisioning := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtimeAfterProvisioning.Spec.Shoot.Provider.AdditionalWorkers, 1)

		// when - update pool-a labels and add pool-b
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				"context": {
					"globalaccount_id": "g-account-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"additionalWorkerNodePools": [
						{
							"name": "pool-a",
							"machineType": "m6i.large",
							"haZones": true,
							"autoScalerMin": 3,
							"autoScalerMax": 20,
							"labels": {"env": "prod"}
						},
						{
							"name": "pool-b",
							"machineType": "m6i.large",
							"haZones": true,
							"autoScalerMin": 3,
							"autoScalerMax": 20,
							"labels": {"team": "platform"}
						}
					]
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		// then - both pools present with their respective labels
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 2)
		suite.assertAdditionalWorkerLabels(t, runtime.Spec.Shoot.Provider, "pool-a", map[string]string{"env": "prod"})
		suite.assertAdditionalWorkerLabels(t, runtime.Spec.Shoot.Provider, "pool-b", map[string]string{"team": "platform"})
	})

	t.Run("should remove labels from additional worker node pool", func(t *testing.T) {
		// given
		cfg := fixConfig()
		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				"context": {
					"globalaccount_id": "g-account-id",
					"subaccount_id": "sub-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"name": "testing-cluster",
					"region": "eu-central-1",
					"additionalWorkerNodePools": [
						{
							"name": "labeled-pool",
							"machineType": "m6i.large",
							"haZones": true,
							"autoScalerMin": 3,
							"autoScalerMax": 20,
							"labels": {"env": "prod"}
						}
					]
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)
		runtimeAfterProvisioning := suite.GetRuntimeResourceByInstanceID(iid)
		suite.assertAdditionalWorkerLabels(t, runtimeAfterProvisioning.Spec.Shoot.Provider, "labeled-pool", map[string]string{"env": "prod"})

		// when - remove labels
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				"context": {
					"globalaccount_id": "g-account-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"additionalWorkerNodePools": [
						{
							"name": "labeled-pool",
							"machineType": "m6i.large",
							"haZones": true,
							"autoScalerMin": 3,
							"autoScalerMax": 20,
							"labels": {}
						}
					]
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		// then
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		suite.assertAdditionalWorkerLabels(t, runtime.Spec.Shoot.Provider, "labeled-pool", nil)
	})
}

func TestUpdateOIDC(t *testing.T) {
	t.Run("should update OIDC object with OIDC list", func(t *testing.T) {
		// given
		cfg := fixConfig()
		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"subaccount_id": "sub-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"name": "testing-cluster",
					"oidc": {
						"clientID": "id-initial",
						"signingAlgs": ["PS512"],
						"issuerURL": "https://issuer.url.com"
					},
					"region": "eu-central-1"
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)

		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"oidc": {
						"list": [
							{
								"clientID": "id-ooo",
								"signingAlgs": ["RS256"],
								"issuerURL": "https://issuer.url.com",
								"groupsClaim": "groups",
                				"groupsPrefix": "-",
								"usernameClaim": "sub",
                				"usernamePrefix": "-"
							},
							{
								"clientID": "id-ooo2",
								"signingAlgs": ["RS256"],
								"issuerURL": "https://issuer.url.com",
								"groupsClaim": "groups",
                				"groupsPrefix": "-",
								"usernameClaim": "sub",
                				"usernamePrefix": "-"
							}
						]
					}
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)

		assert.Equal(t, "id-ooo", *(*runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig)[0].ClientID)
		assert.Equal(t, "id-ooo2", *(*runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig)[1].ClientID)
		assert.Len(t, *runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig, 2)
	})
	t.Run("should update OIDC object with OIDC object", func(t *testing.T) {
		// given
		suite := NewBrokerSuiteTest(t)
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"subaccount_id": "sub-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"name": "testing-cluster",
					"oidc": {
						"clientID": "id-initial",
						"signingAlgs": ["PS512"],
						"issuerURL": "https://issuer.url.com"
					},
					"region": "eu-central-1"
				}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)

		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"oidc": {
						"clientID": "id-ooo",
						"signingAlgs": ["PS512"],
						"issuerURL": "https://issuer.url.com"
					}
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)

		assert.Len(t, *runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig, 1)
		assert.Equal(t, "id-ooo", *(*runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig)[0].ClientID)
	})
	t.Run("should remove previously set required claims", func(t *testing.T) {
		// given
		cfg := fixConfig()
		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"subaccount_id": "sub-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"name": "testing-cluster",
					"oidc": {
						"clientID": "id-initial",
						"signingAlgs": ["PS512"],
						"issuerURL": "https://issuer.url.com",
						"requiredClaims": ["claim1=value1", "claim2=value2"]
					},
					"region": "eu-central-1"
				}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)

		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"oidc": {
						"clientID": "id-ooo",
						"signingAlgs": ["PS512"],
						"issuerURL": "https://issuer.url.com",
						"requiredClaims": ["-"]
					}
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)

		assert.Equal(t, "id-ooo", *(*runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig)[0].ClientID)
		assert.Nil(t, (*runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig)[0].RequiredClaims)
		assert.Len(t, *runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig, 1)
	})
	t.Run("should reject update OIDC list with OIDC object", func(t *testing.T) {
		// given
		cfg := fixConfig()
		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"subaccount_id": "sub-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"name": "testing-cluster",
					"oidc": {
						"list": [
							{
								"clientID": "id-ooo",
								"signingAlgs": ["RS256"],	
								"groupsClaim": "fakeGroups",
								"usernameClaim": "fakeUsernameClaim",
								"usernamePrefix": "::",
								"groupsPrefix": "-",
								"issuerURL": "https://issuer.url.com"
							},
							{
								"clientID": "id-ooo2",
								"groupsClaim": "fakeGroups",
								"usernameClaim": "fakeUsernameClaim",
								"usernamePrefix": "::",
								"groupsPrefix": "-",
								"signingAlgs": ["RS256"],
								"issuerURL": "https://issuer.url.com"
							}
						]
					},
					"region": "eu-central-1"
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)

		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"oidc": {
						"clientID": "id-client",
						"signingAlgs": ["PS512"],
						"issuerURL": "https://issuer.url.com"
					}
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})
	t.Run("should reject update empty OIDC list with OIDC object that has no values", func(t *testing.T) {
		// given
		cfg := fixConfig()
		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"subaccount_id": "sub-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"name": "testing-cluster",
					"oidc": {
						"list": []
					},
					"region": "eu-central-1"
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)

		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"oidc": {
						"clientID": "",
						"signingAlgs": [],
						"issuerURL": ""
					}
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})
	t.Run("should update OIDC list with OIDC list", func(t *testing.T) {
		// given
		cfg := fixConfig()
		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"subaccount_id": "sub-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"name": "testing-cluster",
					"oidc": {
						"list": [
							{
								"clientID": "id-ooo",
								"signingAlgs": ["RS256"],	
								"groupsClaim": "fakeGroups",
								"usernameClaim": "fakeUsernameClaim",
								"usernamePrefix": "::",
								"groupsPrefix": "-",
								"issuerURL": "https://issuer.url.com"
							},
							{
								"clientID": "id-ooo2",
								"groupsClaim": "fakeGroups",
								"usernameClaim": "fakeUsernameClaim",
								"usernamePrefix": "::",
								"groupsPrefix": "-",
								"signingAlgs": ["RS256"],
								"issuerURL": "https://issuer.url.com"
							}
						]
					},
					"region": "eu-central-1"
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)

		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"oidc": {
						"list": [
							{
								"clientID": "new-id-ooo",
								"groupsClaim": "fakeGroups",
								"usernameClaim": "fakeUsernameClaim",
								"usernamePrefix": "::",
								"signingAlgs": ["RS256"],
								"groupsPrefix": "-",
								"issuerURL": "https://issuer.url.com"
							}
						]
					}
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)

		assert.Equal(t, "new-id-ooo", *(*runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig)[0].ClientID)
		assert.Len(t, *runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig, 1)
	})
	t.Run("should update OIDC object with empty OIDC list", func(t *testing.T) {
		// given
		cfg := fixConfig()
		suite := NewBrokerSuiteTest(t, WithConfig(cfg))

		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"subaccount_id": "sub-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"name": "testing-cluster",
					"oidc": {
						"clientID": "id-initial",
						"signingAlgs": ["PS512"],
						"issuerURL": "https://issuer.url.com"
					},
					"region": "eu-central-1"
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)

		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"oidc": {
						"list": []
					}
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)

		assert.Len(t, *runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig, 0)
	})
	t.Run("should remove JWKS from OIDC config", func(t *testing.T) {
		// given
		cfg := fixConfig()
		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"subaccount_id": "sub-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"name": "testing-cluster",
					"oidc": {
						"clientID": "id-initial",
						"signingAlgs": ["PS512"],
						"issuerURL": "https://issuer.url.com",
						"encodedJwksArray": "andrcy10b2tlbi1kZWZhdWx0"
					},
					"region": "eu-central-1"
				}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)

		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"oidc": {
						"clientID": "id-ooo",
						"signingAlgs": ["PS512"],
						"issuerURL": "https://issuer.url.com",
						"encodedJwksArray": "-"
					}
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)

		assert.Equal(t, "id-ooo", *(*runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig)[0].ClientID)
		assert.Nil(t, (*runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig)[0].JWKS)
		assert.Len(t, *runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig, 1)
	})
	t.Run("should not remove JWKS from OIDC config", func(t *testing.T) {
		// given
		cfg := fixConfig()
		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"subaccount_id": "sub-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"name": "testing-cluster",
					"oidc": {
						"clientID": "id-initial",
						"signingAlgs": ["PS512"],
						"issuerURL": "https://issuer.url.com",
						"encodedJwksArray": "andrcy10b2tlbi1kZWZhdWx0"
					},
					"region": "eu-central-1"
				}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)

		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"plan_id": "5cb3d976-b85c-42ea-a636-79cadda109a9",
				"context": {
					"globalaccount_id": "g-account-id",
					"user_id": "john.smith@email.com"
				},
				"parameters": {
					"oidc": {
						"clientID": "id-ooo",
						"signingAlgs": ["PS512"],
						"issuerURL": "https://issuer.url.com"
					}
				}
			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)

		assert.Equal(t, "id-ooo", *(*runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig)[0].ClientID)
		jwks, _ := base64.StdEncoding.DecodeString("andrcy10b2tlbi1kZWZhdWx0")
		assert.Equal(t, jwks, (*runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig)[0].JWKS)
		assert.Len(t, *runtime.Spec.Shoot.Kubernetes.KubeAPIServer.AdditionalOidcConfig, 1)
	})
}

func TestUpdateGlobalAccountID(t *testing.T) {
	// given
	cfg := fixConfig()
	cfg.Broker.SubaccountMovementEnabled = true
	suite := NewBrokerSuiteTest(t, WithConfig(cfg))
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
						"name": "testing-cluster",
						"region": "eu-central-1"
			}
   }`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.waitForRuntimeAndMakeItReady(opID)

	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "new-g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
			}
   }`)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOperationID := suite.DecodeOperationID(resp)

	suite.WaitForOperationState(updateOperationID, domain.Succeeded)

	actions, err := suite.db.Actions().ListActionsByInstanceID(iid)
	assert.NoError(t, err)
	require.Len(t, actions, 1)
	assert.Equal(t, actions[0].Type, pkg.SubaccountMovementActionType)
	assert.Equal(t, actions[0].Message, "Subaccount sub-id moved from Global Account g-account-id to new-g-account-id.")
	assert.Equal(t, actions[0].OldValue, "g-account-id")
	assert.Equal(t, actions[0].NewValue, "new-g-account-id")
}

func TestUpdate_ZonesDiscovery(t *testing.T) {
	// given
	cfg := fixConfig()
	cfg.ProvidersConfigurationFilePath = providersZonesDiscovery

	suite := NewBrokerSuiteTest(t, WithConfig(cfg))
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "g-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "us-east-1",
							"additionalWorkerNodePools": [
								{
									"name": "name-1",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								}
							]
						}
   			}`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.waitForRuntimeAndMakeItReady(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	runtime := suite.GetRuntimeResourceByInstanceID(iid)
	assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 1)
	suite.assertAdditionalWorkerZones(t, runtime.Spec.Shoot.Provider, "name-1", 3, "zone-d", "zone-e", "zone-f", "zone-g")

	// when
	// OSB update:
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "name-1",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "name-2",
									"machineType": "m5.xlarge",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "name-3",
									"machineType": "c7i.large",
									"haZones": false,
									"autoScalerMin": 1,
									"autoScalerMax": 1
								}
							]
						}
   			}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	upgradeOperationID := suite.DecodeOperationID(resp)

	// then
	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
	runtime = suite.GetRuntimeResourceByInstanceID(iid)
	assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 3)
	suite.assertAdditionalWorkerZones(t, runtime.Spec.Shoot.Provider, "name-1", 3, "zone-d", "zone-e", "zone-f", "zone-g")
	suite.assertAdditionalWorkerZones(t, runtime.Spec.Shoot.Provider, "name-2", 3, "zone-h", "zone-i", "zone-j", "zone-k")
	suite.assertAdditionalWorkerZones(t, runtime.Spec.Shoot.Provider, "name-3", 1, "zone-l", "zone-m")
}

func TestUpdateClusterName(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
						"name": "testing-cluster",
						"region": "eu-central-1"
			}
   }`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.waitForRuntimeAndMakeItReady(opID)

	suite.WaitForOperationState(opID, domain.Succeeded)

	gotInstance := suite.GetInstance(iid)
	assert.Equal(t, "testing-cluster", gotInstance.Parameters.Parameters.Name)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   "service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   "plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   "context": {
					   "sm_operator_credentials": {
						   "clientid": "cid",
						   "clientsecret": "cs",
						   "url": "url",
						   "sm_url": "sm_url"
					   },
					   "globalaccount_id": "g-account-id",
					   "subaccount_id": "sub-id",
					   "user_id": "john.smith@email.com"
				   },
					"parameters": {
						"name": "updated-name"
			}
   }`)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOperationID := suite.DecodeOperationID(resp)

	suite.WaitForOperationState(updateOperationID, domain.Succeeded)

	gotInstance = suite.GetInstance(iid)
	assert.Equal(t, "updated-name", gotInstance.Parameters.Parameters.Name)
}

func TestUpdate_CredentialsBinding(t *testing.T) {
	// given
	cfg := fixConfig()
	cfg.ProvidersConfigurationFilePath = providersZonesDiscovery

	suite := NewBrokerSuiteTest(t, WithConfig(cfg))
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "g-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "us-east-1",
							"additionalWorkerNodePools": [
								{
									"name": "name-1",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								}
							]
						}
   			}`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.waitForRuntimeAndMakeItReady(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	runtime := suite.GetRuntimeResourceByInstanceID(iid)
	assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 1)
	suite.assertAdditionalWorkerZones(t, runtime.Spec.Shoot.Provider, "name-1", 3, "zone-d", "zone-e", "zone-f", "zone-g")

	// when
	// OSB update:
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "name-1",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "name-2",
									"machineType": "m5.xlarge",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "name-3",
									"machineType": "c7i.large",
									"haZones": false,
									"autoScalerMin": 1,
									"autoScalerMax": 1
								}
							]
						}
   			}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	upgradeOperationID := suite.DecodeOperationID(resp)

	// then
	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
	runtime = suite.GetRuntimeResourceByInstanceID(iid)
	assert.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 3)
	suite.assertAdditionalWorkerZones(t, runtime.Spec.Shoot.Provider, "name-1", 3, "zone-d", "zone-e", "zone-f", "zone-g")
	suite.assertAdditionalWorkerZones(t, runtime.Spec.Shoot.Provider, "name-2", 3, "zone-h", "zone-i", "zone-j", "zone-k")
	suite.assertAdditionalWorkerZones(t, runtime.Spec.Shoot.Provider, "name-3", 1, "zone-l", "zone-m")
}

func TestUpdateWithMaxPods(t *testing.T) {
	t.Run("whitelisted global account ID", func(t *testing.T) {
		// given
		cfg := fixConfig()

		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "whitelisted-global-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "eu-central-1"
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "whitelisted-global-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "name-1",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "name-2",
									"machineType": "m5.large",
									"haZones": false,
									"autoScalerMin": 4,
									"autoScalerMax": 21
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		// then
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		assert.Equal(t, int32(200), *runtime.Spec.Shoot.Provider.Workers[0].Kubernetes.Kubelet.MaxPods)
		for _, additionalWorker := range *runtime.Spec.Shoot.Provider.AdditionalWorkers {
			assert.Equal(t, int32(200), *additionalWorker.Kubernetes.Kubelet.MaxPods)
		}
	})

	t.Run("not whitelisted global account ID", func(t *testing.T) {
		// given
		cfg := fixConfig()

		suite := NewBrokerSuiteTest(t, WithConfig(cfg))
		defer suite.TearDown()
		iid := uuid.New().String()

		resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
			`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "not-whitelisted-global-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "eu-central-1"
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		opID := suite.DecodeOperationID(resp)
		suite.waitForRuntimeAndMakeItReady(opID)
		suite.WaitForOperationState(opID, domain.Succeeded)

		// when
		// OSB update:
		resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "not-whitelisted-global-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"additionalWorkerNodePools": [
								{
									"name": "name-1",
									"machineType": "m6i.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "name-2",
									"machineType": "m5.large",
									"haZones": false,
									"autoScalerMin": 4,
									"autoScalerMax": 21
								}
							]
						}
   			}`)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		upgradeOperationID := suite.DecodeOperationID(resp)

		// then
		suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
		runtime := suite.GetRuntimeResourceByInstanceID(iid)
		require.Nil(t, runtime.Spec.Shoot.Provider.Workers[0].Kubernetes)
		for _, additionalWorker := range *runtime.Spec.Shoot.Provider.AdditionalWorkers {
			require.Nil(t, additionalWorker.Kubernetes)
		}
	})
}

func TestUpdateWithVersionAgnosticMachineTypes(t *testing.T) {
	// given
	cfg := fixConfig()

	suite := NewBrokerSuiteTest(t, WithConfig(cfg))
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
				   		"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				   		"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
				   		"context": {
					   		"globalaccount_id": "g-account-id",
					   		"subaccount_id": "sub-id",
					   		"user_id": "john.smith@email.com"
				   		},
						"parameters": {
							"name": "testing-cluster",
							"region": "eu-central-1",
							"machineType": "mi.large",
							"additionalWorkerNodePools": [
								{
									"name": "name-1",
									"machineType": "ri.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								}
							]
						}
   			}`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.waitForRuntimeAndMakeItReady(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when
	// OSB update:
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
       					"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
       					"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
       					"context": {
           					"globalaccount_id": "g-account-id",
           					"user_id": "john.smith@email.com"
       					},
						"parameters": {
							"machineType": "mi.16xlarge",
							"additionalWorkerNodePools": [
								{
									"name": "name-1",
									"machineType": "ri.large",
									"haZones": true,
									"autoScalerMin": 3,
									"autoScalerMax": 20
								},
								{
									"name": "name-2",
									"machineType": "ri.16xlarge",
									"haZones": false,
									"autoScalerMin": 4,
									"autoScalerMax": 21
								}
							]
						}
   			}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	upgradeOperationID := suite.DecodeOperationID(resp)

	// then
	suite.WaitForOperationState(upgradeOperationID, domain.Succeeded)
	runtime := suite.GetRuntimeResourceByInstanceID(iid)
	require.Len(t, runtime.Spec.Shoot.Provider.Workers, 1)
	assert.Equal(t, "m7i.16xlarge", runtime.Spec.Shoot.Provider.Workers[0].Machine.Type)
	require.NotNil(t, runtime.Spec.Shoot.Provider.AdditionalWorkers)
	require.Len(t, *runtime.Spec.Shoot.Provider.AdditionalWorkers, 2)
	assert.Equal(t, "r8i.large", (*runtime.Spec.Shoot.Provider.AdditionalWorkers)[0].Machine.Type)
	assert.Equal(t, "r8i.16xlarge", (*runtime.Spec.Shoot.Provider.AdditionalWorkers)[1].Machine.Type)
}

func TestUpdateAutoScalerMinReflectedInRuntimes(t *testing.T) {
	// given
	cfg := fixConfig()
	suite := NewBrokerSuiteTest(t, WithConfig(cfg))
	defer suite.TearDown()
	iid := uuid.New().String()

	// provision with autoScalerMin=4
	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu21/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster",
				"region": "eu-central-1",
				"autoScalerMin": 4,
				"autoScalerMax": 10
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// update autoScalerMin to 5
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu21/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {},
			"parameters": {
				"autoScalerMin": 5
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	updateOpID1 := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID1, domain.Succeeded)

	// update autoScalerMin to 6
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu21/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {},
			"parameters": {
				"autoScalerMin": 6
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	updateOpID2 := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID2, domain.Succeeded)

	// when: call runtimes endpoint
	resp = suite.CallAPI("GET", fmt.Sprintf("runtimes?instance_id=%s", iid), "")
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var runtimes pkg.RuntimesPage
	err = json.Unmarshal(body, &runtimes)
	require.NoError(t, err)

	require.Equal(t, 1, runtimes.TotalCount)
	rt := runtimes.Data[0]

	// then: instance-level parameters reflect the latest updated value
	require.NotNil(t, rt.Parameters.AutoScalerMin)
	assert.Equal(t, 6, *rt.Parameters.AutoScalerMin)

	// provisioning operation carries the initial value
	require.NotNil(t, rt.Status.Provisioning)
	require.NotNil(t, rt.Status.Provisioning.Parameters.AutoScalerMin)
	assert.Equal(t, 4, *rt.Status.Provisioning.Parameters.AutoScalerMin)

	// two update operations with values set at each update
	require.NotNil(t, rt.Status.Update)
	require.Equal(t, 2, rt.Status.Update.Count)

	// operations returned newest-first
	require.NotNil(t, rt.Status.Update.Data[0].Parameters.AutoScalerMin)
	assert.Equal(t, 6, *rt.Status.Update.Data[0].Parameters.AutoScalerMin)
	require.NotNil(t, rt.Status.Update.Data[1].Parameters.AutoScalerMin)
	assert.Equal(t, 5, *rt.Status.Update.Data[1].Parameters.AutoScalerMin)
}

func TestUpdateAuditLogAccess(t *testing.T) {
	// given
	cfg := fixConfig()
	cfg.Broker.AuditLogAccess = true
	suite := NewBrokerSuiteTest(t, WithConfig(cfg))
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster",
				"region": "eu-central-1"
			}
	}`)
	defer func() { _ = resp.Body.Close() }()

	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)
	runtime := suite.GetRuntimeResourceByInstanceID(iid)
	require.Nil(t, runtime.Spec.AuditLogAccessEnabled)

	// when
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"auditLogAccess": true
			}
	}`)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then
	runtime = suite.GetRuntimeResourceByInstanceID(iid)
	require.NotNil(t, runtime.Spec.AuditLogAccessEnabled)
	assert.True(t, *runtime.Spec.AuditLogAccessEnabled)
}

func TestUpdateBTPCredentials_SecretUpdatedOnSKR(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	// provision with initial credentials
	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "old-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when — PATCH with rotated credentials
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "new-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — update operation's PreviousParameters holds the old credentials
	updateOp := suite.GetOperation(updateOpID)
	require.NotNil(t, updateOp.PreviousParameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "old-secret", updateOp.PreviousParameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "cid", updateOp.PreviousParameters.ErsContext.SMOperatorCredentials.ClientID)

	// then — DB instance has the new credentials persisted
	finalInstance := suite.GetInstance(iid)
	require.NotNil(t, finalInstance.Parameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "new-secret", finalInstance.Parameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "cid", finalInstance.Parameters.ErsContext.SMOperatorCredentials.ClientID)
	assert.Equal(t, "https://sm.url", finalInstance.Parameters.ErsContext.SMOperatorCredentials.ServiceManagerURL)
	assert.Equal(t, "https://token.url", finalInstance.Parameters.ErsContext.SMOperatorCredentials.URL)

	// then — sap-btp-manager on the SKR cluster has the new credentials
	secret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("new-secret"), secret.Data["clientsecret"])
	assert.Equal(t, []byte("cid"), secret.Data["clientid"])
	assert.Equal(t, []byte("https://sm.url"), secret.Data["sm_url"])
	assert.Equal(t, []byte("https://token.url"), secret.Data["tokenurl"])
	assert.NotEmpty(t, secret.Data["cluster_id"])
}

func TestUpdateBTPCredentials_MinimalOSBPayload_SecretUpdatedOnSKR(t *testing.T) {
	// OSB spec: on update, only service_id is required. plan_id, globalaccount_id, user_id and
	// parameters are all optional. This verifies KEB processes a minimal credentials-only PATCH
	// that carries just service_id and context.sm_operator_credentials.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	// provision with initial credentials
	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "old-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when — minimal OSB PATCH: only service_id and the rotated credentials, no plan_id, no parameters
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "new-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				}
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — DB instance has the new credentials persisted
	finalInstance := suite.GetInstance(iid)
	require.NotNil(t, finalInstance.Parameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "new-secret", finalInstance.Parameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "cid", finalInstance.Parameters.ErsContext.SMOperatorCredentials.ClientID)

	// then — sap-btp-manager on the SKR cluster has the new credentials
	secret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("new-secret"), secret.Data["clientsecret"])
	assert.Equal(t, []byte("cid"), secret.Data["clientid"])
	assert.Equal(t, []byte("https://sm.url"), secret.Data["sm_url"])
	assert.Equal(t, []byte("https://token.url"), secret.Data["tokenurl"])
}

// provisionInstanceWithInitialBTPCredentials provisions an instance with a full set of initial
// sm_operator_credentials and returns its instance ID.
func provisionInstanceWithInitialBTPCredentials(t *testing.T, suite *BrokerSuiteTest) string {
	t.Helper()
	iid := uuid.New().String()
	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "old-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)
	return iid
}

func TestUpdateBTPCredentials_ClusterIDStableAcrossUpdates(t *testing.T) {
	// The cluster_id is generated once during provisioning (for an instance with SM credentials)
	// and must stay the same across subsequent credential updates — the update step reads it, it
	// never regenerates it. This guards against a regression where an update would mint a new
	// cluster_id and detach the Secret from the one stored in the KEB database.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := provisionInstanceWithInitialBTPCredentials(t, suite)

	// cluster_id written at provisioning
	secretProvisioned := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	clusterID := secretProvisioned.Data["cluster_id"]
	require.NotEmpty(t, clusterID, "provisioning with credentials must write a cluster_id")

	rotate := func(newSecret string) {
		resp := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
			fmt.Sprintf(`{
				"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
				"context": {
					"sm_operator_credentials": {
						"clientid": "cid",
						"clientsecret": %q,
						"url": "https://token.url",
						"sm_url": "https://sm.url"
					}
				}
			}`, newSecret))
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusAccepted, resp.StatusCode)
		suite.WaitForOperationState(suite.DecodeOperationID(resp), domain.Succeeded)
	}

	// two successive credential rotations
	rotate("rotated-secret-1")
	secretAfter1 := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, clusterID, secretAfter1.Data["cluster_id"], "cluster_id must be stable after the first credential update")

	rotate("rotated-secret-2")
	secretAfter2 := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, clusterID, secretAfter2.Data["cluster_id"], "cluster_id must be stable after the second credential update")
}

func TestUpdateBTPCredentials_MinimalOSBPayload_PartialRotation_SecretUpdatedFieldsPreserved(t *testing.T) {
	// Minimal OSB PATCH (service_id + context only, no plan_id/parameters) rotating only clientsecret.
	// The other credential fields must be preserved from the DB and the Secret updated on the SKR.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := provisionInstanceWithInitialBTPCredentials(t, suite)

	resp := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"context": {
				"sm_operator_credentials": {
					"clientsecret": "rotated-secret"
				}
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — clientsecret rotated, all other fields preserved on the SKR Secret
	secret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("rotated-secret"), secret.Data["clientsecret"])
	assert.Equal(t, []byte("cid"), secret.Data["clientid"], "clientid must be preserved")
	assert.Equal(t, []byte("https://sm.url"), secret.Data["sm_url"], "sm_url must be preserved")
	assert.Equal(t, []byte("https://token.url"), secret.Data["tokenurl"], "tokenurl must be preserved")
}

func TestUpdateBTPCredentials_MinimalOSBPayload_NoChange_SecretNotWritten(t *testing.T) {
	// Minimal OSB PATCH resending the identical credentials. A request carrying
	// sm_operator_credentials always creates an operation (HTTP 202) so the cluster-side Secret is
	// reconciled; the idempotent sync step finds it already up to date and does not rewrite it.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := provisionInstanceWithInitialBTPCredentials(t, suite)

	secretBefore := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	rvBefore := secretBefore.ResourceVersion

	resp := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "old-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				}
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — the Secret on the SKR was not rewritten
	secretAfter := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, rvBefore, secretAfter.ResourceVersion, "Secret must not be rewritten when nothing changed")
	assert.Equal(t, []byte("old-secret"), secretAfter.Data["clientsecret"])
}

func TestUpdateBTPCredentials_MinimalOSBPayload_SkipReconciliationLabel_RotationOnly(t *testing.T) {
	// Minimal OSB PATCH rotating clientsecret while the Secret carries the skip-reconciliation label
	// and its stable fields + cluster_id match: KEB removes the label and writes the new credentials.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := provisionInstanceWithInitialBTPCredentials(t, suite)

	existingSecret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	existingSecret.Labels[btpmgrcredentials.SkipReconciliationLabel] = "true"
	require.NoError(t, suite.k8sSKR.Update(context.Background(), existingSecret))

	resp := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "rotated-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				}
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — label removed and new clientsecret written
	secretAfter := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.NotEqual(t, "true", secretAfter.Labels[btpmgrcredentials.SkipReconciliationLabel], "skip-reconciliation label must be removed")
	assert.Equal(t, []byte("rotated-secret"), secretAfter.Data["clientsecret"], "new clientsecret must be written")
}

func TestUpdateBTPCredentials_MinimalOSBPayload_EmptyContext_NoChange(t *testing.T) {
	// Minimal OSB PATCH with service_id and an empty context: no credentials, no parameters.
	// Nothing changes, so the broker responds synchronously (HTTP 200) and the Secret is untouched.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := provisionInstanceWithInitialBTPCredentials(t, suite)

	secretBefore := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	rvBefore := secretBefore.ResourceVersion

	resp := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"context": {}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// then — the Secret on the SKR was not touched
	secretAfter := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, rvBefore, secretAfter.ResourceVersion, "Secret must not be touched by an empty-context update")
}

func TestUpdateBTPCredentials_MinimalOSBPayload_CredentialsAndParameters(t *testing.T) {
	// Minimal OSB PATCH (service_id only, no plan_id/user_id) carrying both rotated credentials
	// and a parameters change. Both are processed: the Secret is synced and the parameter is applied.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	// provision on the AWS plan so machineType is a valid parameter
	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "old-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"name": "testing-cluster", "region": "us-east-1"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when — minimal OSB PATCH with both rotated credentials and a machineType change
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "new-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				}
			},
			"parameters": {"machineType": "m5.2xlarge"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — credentials synced on the SKR Secret
	secret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("new-secret"), secret.Data["clientsecret"])
	assert.Equal(t, []byte("cid"), secret.Data["clientid"])

	// then — the parameter change is persisted on the instance
	finalInstance := suite.GetInstance(iid)
	require.NotNil(t, finalInstance.Parameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "new-secret", finalInstance.Parameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "m5.2xlarge", *finalInstance.Parameters.Parameters.MachineType)
}

func TestUpdateBTPCredentials_NoWriteWhenUnchanged(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	// provision with initial credentials
	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "same-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// capture ResourceVersion after provisioning wrote the initial secret
	secretBefore := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	rvBefore := secretBefore.ResourceVersion

	// when — PATCH with the same credentials (no rotation)
	// A request carrying sm_operator_credentials always creates an operation (202) so the
	// cluster-side Secret is reconciled; the idempotent sync step then leaves it untouched.
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "same-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — secret ResourceVersion is unchanged (the sync step wrote nothing)
	secretAfter := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, rvBefore, secretAfter.ResourceVersion, "secret should not have been written when credentials are unchanged")
}

func TestUpdateBTPCredentials_PartialCredentials(t *testing.T) {
	// given — provision with full credentials
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "original-cid",
					"clientsecret": "original-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"name": "testing-cluster"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when — PATCH with only clientsecret rotated
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientsecret": "rotated-secret"
				},
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — DB instance has the merge applied: only clientsecret changed, other fields preserved
	finalInstance := suite.GetInstance(iid)
	require.NotNil(t, finalInstance.Parameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "rotated-secret", finalInstance.Parameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "original-cid", finalInstance.Parameters.ErsContext.SMOperatorCredentials.ClientID)
	assert.Equal(t, "https://sm.url", finalInstance.Parameters.ErsContext.SMOperatorCredentials.ServiceManagerURL)
	assert.Equal(t, "https://token.url", finalInstance.Parameters.ErsContext.SMOperatorCredentials.URL)

	// then — PreviousParameters holds the pre-merge credentials (original-secret, not rotated-secret)
	updateOp := suite.GetOperation(updateOpID)
	require.NotNil(t, updateOp.PreviousParameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "original-secret", updateOp.PreviousParameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "original-cid", updateOp.PreviousParameters.ErsContext.SMOperatorCredentials.ClientID)

	// then — the instance the operation belongs to has the new merged credentials
	updatedInstance := suite.GetInstance(updateOp.InstanceID)
	require.NotNil(t, updatedInstance.Parameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "rotated-secret", updatedInstance.Parameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "original-cid", updatedInstance.Parameters.ErsContext.SMOperatorCredentials.ClientID)

	// then — sap-btp-manager on SKR reflects the same merged state
	secret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("rotated-secret"), secret.Data["clientsecret"])
	assert.Equal(t, []byte("original-cid"), secret.Data["clientid"])
	assert.Equal(t, []byte("https://sm.url"), secret.Data["sm_url"])
	assert.Equal(t, []byte("https://token.url"), secret.Data["tokenurl"])
	assert.NotEmpty(t, secret.Data["cluster_id"])
}

func TestUpdateBTPCredentials_SecretHasKEBLabelsAndAnnotations(t *testing.T) {
	// given
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "initial-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"name": "testing-cluster"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when — PATCH with new credentials
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "new-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — secret carries the KEB-managed labels and warning annotation
	secret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, btpmgrcredentials.BtpManagerLabels, secret.Labels)
	assert.Equal(t, btpmgrcredentials.BtpManagerAnnotations, secret.Annotations)
}

func TestUpdateBTPCredentials_NoCredentialsInPatch_SecretUnchanged(t *testing.T) {
	// given — provision with credentials so the secret exists
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "initial-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"name": "testing-cluster", "region": "us-east-1"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	secretBefore := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	rvBefore := secretBefore.ResourceVersion

	// when — PATCH with machine type only, no sm_operator_credentials
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"machineType": "m5.2xlarge"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — secret not touched (step gated on SMOperatorCredentials != nil)
	secretAfter := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, rvBefore, secretAfter.ResourceVersion, "secret should not be written when no credentials in PATCH")

	// then — instance credentials are unchanged in the DB
	finalInstance := suite.GetInstance(iid)
	require.NotNil(t, finalInstance.Parameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "initial-secret", finalInstance.Parameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "cid", finalInstance.Parameters.ErsContext.SMOperatorCredentials.ClientID)
}

func TestUpdateBTPCredentials_ContextAndParametersTogether(t *testing.T) {
	// Verifies that a PATCH carrying both sm_operator_credentials in the context
	// and a parameters change (machineType) is handled correctly:
	// - credentials are synced to the sap-btp-manager secret on SKR
	// - the parameter change is persisted on the instance
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	// provision with full credentials
	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "initial-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"name": "testing-cluster", "region": "us-east-1"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when — PATCH with both new credentials AND a parameters change
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "new-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"machineType": "m5.2xlarge"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — credentials updated on SKR
	secret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("new-secret"), secret.Data["clientsecret"])
	assert.Equal(t, []byte("cid"), secret.Data["clientid"])

	// then — parameter change persisted on the instance
	finalInstance := suite.GetInstance(iid)
	require.NotNil(t, finalInstance.Parameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "new-secret", finalInstance.Parameters.ErsContext.SMOperatorCredentials.ClientSecret)
}

func TestUpdateBTPCredentials_UpdateSuspendUnsuspendUpdate(t *testing.T) {
	// Trial instance, full lifecycle:
	//   provision -> update SM creds -> suspend -> unsuspend -> update SM creds
	// After every stage we assert: (a) the sap-btp-manager secret on the SKR holds the right
	// values, (b) the previous values are captured where applicable, (c) the instance in the DB is correct.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	// ── provision trial with full credentials ──────────────────────────────────
	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid-1",
					"clientsecret": "secret-1",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"name": "trial-test"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	provisionOpID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(provisionOpID)
	suite.WaitForOperationState(provisionOpID, domain.Succeeded)

	// assert — secret seeded at provision time, instance active with initial creds
	secret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("cid-1"), secret.Data["clientid"])
	assert.Equal(t, []byte("secret-1"), secret.Data["clientsecret"])
	assert.Equal(t, []byte("https://sm.url"), secret.Data["sm_url"])
	assert.Equal(t, []byte("https://token.url"), secret.Data["tokenurl"])

	instance := suite.GetInstance(iid)
	require.NotNil(t, instance.Parameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "cid-1", instance.Parameters.ErsContext.SMOperatorCredentials.ClientID)
	assert.Equal(t, "secret-1", instance.Parameters.ErsContext.SMOperatorCredentials.ClientSecret)

	// ── 1st SM credentials update (rotate clientsecret) ─────────────────────────
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientsecret": "secret-2"
				},
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	update1OpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(update1OpID, domain.Succeeded)

	// assert — new clientsecret on SKR, stable fields preserved
	secret = suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("secret-2"), secret.Data["clientsecret"])
	assert.Equal(t, []byte("cid-1"), secret.Data["clientid"])
	assert.Equal(t, []byte("https://sm.url"), secret.Data["sm_url"])
	assert.Equal(t, []byte("https://token.url"), secret.Data["tokenurl"])

	// assert — previous values captured on the operation, DB has merged creds
	update1Op := suite.GetOperation(update1OpID)
	require.NotNil(t, update1Op.PreviousParameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "secret-1", update1Op.PreviousParameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "cid-1", update1Op.PreviousParameters.ErsContext.SMOperatorCredentials.ClientID)

	instance = suite.GetInstance(iid)
	assert.Equal(t, "secret-2", instance.Parameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "cid-1", instance.Parameters.ErsContext.SMOperatorCredentials.ClientID)

	// ── suspend (context active:false) ──────────────────────────────────────────
	suite.Log("*** Suspension ***")
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com",
				"active": false
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	suspensionOpID := suite.WaitForLastOperation(iid, domain.InProgress)
	suite.FinishDeprovisioningOperationByKIM(suspensionOpID)
	suite.WaitForOperationState(suspensionOpID, domain.Succeeded)

	// assert — suspension does not touch the secret: it still holds the last-known values
	secret = suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("secret-2"), secret.Data["clientsecret"])
	assert.Equal(t, []byte("cid-1"), secret.Data["clientid"])

	// assert — instance is now inactive in the DB, creds still recorded
	instance = suite.GetInstance(iid)
	require.NotNil(t, instance.Parameters.ErsContext.Active)
	assert.False(t, *instance.Parameters.ErsContext.Active)
	assert.Equal(t, "secret-2", instance.Parameters.ErsContext.SMOperatorCredentials.ClientSecret)

	// ── unsuspend (context active:true) ─────────────────────────────────────────
	suite.Log("*** Unsuspension ***")
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com",
				"active": true
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	suite.processKIMProvisioningByInstanceID(iid)
	suite.WaitForLastOperation(iid, domain.Succeeded)

	// assert — unsuspension re-injects the secret with the preserved creds, instance active again
	secret = suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("secret-2"), secret.Data["clientsecret"])
	assert.Equal(t, []byte("cid-1"), secret.Data["clientid"])
	assert.Equal(t, []byte("https://sm.url"), secret.Data["sm_url"])
	assert.Equal(t, []byte("https://token.url"), secret.Data["tokenurl"])

	instance = suite.GetInstance(iid)
	require.NotNil(t, instance.Parameters.ErsContext.Active)
	assert.True(t, *instance.Parameters.ErsContext.Active)

	// ── 2nd SM credentials update (rotate clientsecret again) ───────────────────
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "7d55d31d-35ae-4438-bf13-6ffdfa107d9f",
			"context": {
				"sm_operator_credentials": {
					"clientsecret": "secret-3"
				},
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	update2OpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(update2OpID, domain.Succeeded)

	// assert — latest clientsecret on SKR, stable fields still preserved
	secret = suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("secret-3"), secret.Data["clientsecret"])
	assert.Equal(t, []byte("cid-1"), secret.Data["clientid"])
	assert.Equal(t, []byte("https://sm.url"), secret.Data["sm_url"])
	assert.Equal(t, []byte("https://token.url"), secret.Data["tokenurl"])

	// assert — previous values on the operation reflect the pre-update state, DB has the latest creds
	update2Op := suite.GetOperation(update2OpID)
	require.NotNil(t, update2Op.PreviousParameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "secret-2", update2Op.PreviousParameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "cid-1", update2Op.PreviousParameters.ErsContext.SMOperatorCredentials.ClientID)

	instance = suite.GetInstance(iid)
	assert.Equal(t, "secret-3", instance.Parameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "cid-1", instance.Parameters.ErsContext.SMOperatorCredentials.ClientID)
}

// provision -> partial update of one field -> partial update of a DIFFERENT field.
// Each PATCH carries only a single credential field; the merge must accumulate both changes
// (the second partial update must not clobber the field set by the first). Asserts the SKR
// secret, the operation's previous values, and the DB instance after each stage.
func TestUpdateBTPCredentials_TwoPartialUpdatesOnDifferentFields(t *testing.T) {
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	// ── provision with full credentials ─────────────────────────────────────────
	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid-1",
					"clientsecret": "secret-1",
					"url": "https://token.url.v1",
					"sm_url": "https://sm.url.v1"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"name": "testing-cluster", "region": "us-east-1"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	provisionOpID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(provisionOpID)
	suite.WaitForOperationState(provisionOpID, domain.Succeeded)

	// ── partial update #1: only clientsecret ────────────────────────────────────
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientsecret": "secret-2"
				},
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	update1OpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(update1OpID, domain.Succeeded)

	// assert — only clientsecret changed; clientid/sm_url/tokenurl preserved
	secret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("secret-2"), secret.Data["clientsecret"])
	assert.Equal(t, []byte("cid-1"), secret.Data["clientid"])
	assert.Equal(t, []byte("https://sm.url.v1"), secret.Data["sm_url"])
	assert.Equal(t, []byte("https://token.url.v1"), secret.Data["tokenurl"])

	// assert — previous values reflect the pre-update state
	update1Op := suite.GetOperation(update1OpID)
	require.NotNil(t, update1Op.PreviousParameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "secret-1", update1Op.PreviousParameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "https://sm.url.v1", update1Op.PreviousParameters.ErsContext.SMOperatorCredentials.ServiceManagerURL)

	// assert — DB holds the merged creds
	instance := suite.GetInstance(iid)
	require.NotNil(t, instance.Parameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "secret-2", instance.Parameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "cid-1", instance.Parameters.ErsContext.SMOperatorCredentials.ClientID)
	assert.Equal(t, "https://sm.url.v1", instance.Parameters.ErsContext.SMOperatorCredentials.ServiceManagerURL)

	// ── partial update #2: only sm_url (a DIFFERENT field) ──────────────────────
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"sm_url": "https://sm.url.v2"
				},
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	update2OpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(update2OpID, domain.Succeeded)

	// assert — sm_url changed, and the clientsecret from update #1 is NOT clobbered
	secret = suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("https://sm.url.v2"), secret.Data["sm_url"])
	assert.Equal(t, []byte("secret-2"), secret.Data["clientsecret"])
	assert.Equal(t, []byte("cid-1"), secret.Data["clientid"])
	assert.Equal(t, []byte("https://token.url.v1"), secret.Data["tokenurl"])

	// assert — previous values reflect the state after update #1 (secret-2, sm_url v1)
	update2Op := suite.GetOperation(update2OpID)
	require.NotNil(t, update2Op.PreviousParameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "secret-2", update2Op.PreviousParameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "https://sm.url.v1", update2Op.PreviousParameters.ErsContext.SMOperatorCredentials.ServiceManagerURL)

	// assert — DB has both accumulated changes: new sm_url AND the earlier clientsecret
	instance = suite.GetInstance(iid)
	assert.Equal(t, "https://sm.url.v2", instance.Parameters.ErsContext.SMOperatorCredentials.ServiceManagerURL)
	assert.Equal(t, "secret-2", instance.Parameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "cid-1", instance.Parameters.ErsContext.SMOperatorCredentials.ClientID)
	assert.Equal(t, "https://token.url.v1", instance.Parameters.ErsContext.SMOperatorCredentials.URL)
}

func TestUpdateBTPCredentials_PartialCredentialsAndParametersTogether(t *testing.T) {
	// Verifies that a PATCH carrying only clientsecret (partial credentials) together with a
	// parameters change (machineType) correctly merges credentials and persists both changes.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	// provision with full credentials
	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "original-cid",
					"clientsecret": "original-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"name": "testing-cluster", "region": "us-east-1"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when — PATCH with only clientsecret AND a parameters change
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientsecret": "rotated-secret"
				},
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"machineType": "m5.2xlarge"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — SKR secret has the new clientsecret, other fields preserved
	secret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("rotated-secret"), secret.Data["clientsecret"])
	assert.Equal(t, []byte("original-cid"), secret.Data["clientid"])
	assert.Equal(t, []byte("https://sm.url"), secret.Data["sm_url"])
	assert.Equal(t, []byte("https://token.url"), secret.Data["tokenurl"])

	// then — instance has merged credentials and the parameter change
	finalInstance := suite.GetInstance(iid)
	require.NotNil(t, finalInstance.Parameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "rotated-secret", finalInstance.Parameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "original-cid", finalInstance.Parameters.ErsContext.SMOperatorCredentials.ClientID)

	// then — PreviousParameters holds the original credentials
	updateOp := suite.GetOperation(updateOpID)
	require.NotNil(t, updateOp.PreviousParameters.ErsContext.SMOperatorCredentials)
	assert.Equal(t, "original-secret", updateOp.PreviousParameters.ErsContext.SMOperatorCredentials.ClientSecret)
	assert.Equal(t, "original-cid", updateOp.PreviousParameters.ErsContext.SMOperatorCredentials.ClientID)
}

func TestUpdateBTPCredentials_SkipReconciliationLabel_RotationOnly_LabelRemovedAndSecretUpdated(t *testing.T) {
	// Secret has skip-reconciliation=true but clientid/sm_url/tokenurl match the incoming creds.
	// This means the label was set only to protect during rotation — KEB removes it and writes new creds.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "initial-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"name": "testing-cluster", "region": "us-east-1"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// add skip-reconciliation label — simulates what an operator does before triggering a rotation
	existingSecret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	existingSecret.Labels[btpmgrcredentials.SkipReconciliationLabel] = "true"
	require.NoError(t, suite.k8sSKR.Update(context.Background(), existingSecret))

	// when — PATCH with same clientid/url/sm_url but rotated clientsecret
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "rotated-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — label removed and new clientsecret written
	secretAfter := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.NotEqual(t, "true", secretAfter.Labels[btpmgrcredentials.SkipReconciliationLabel], "skip-reconciliation label must be removed")
	assert.Equal(t, []byte("rotated-secret"), secretAfter.Data["clientsecret"], "new clientsecret must be written")
}

func TestUpdateBTPCredentials_SkipReconciliationLabel_UserManagedSecret_NotTouched(t *testing.T) {
	// Secret has skip-reconciliation=true AND clientid differs from the incoming creds.
	// The user intentionally manages this secret — KEB must not touch it.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "initial-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"name": "testing-cluster", "region": "us-east-1"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// overwrite secret with different sm_url/tokenurl and add skip-reconciliation label
	// — simulates user who replaced the secret with credentials from a different SM instance
	existingSecret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	existingSecret.Labels[btpmgrcredentials.SkipReconciliationLabel] = "true"
	existingSecret.Data["sm_url"] = []byte("https://user-managed-sm.url")      // different from "https://sm.url"
	existingSecret.Data["tokenurl"] = []byte("https://user-managed-token.url") // different from "https://token.url"
	require.NoError(t, suite.k8sSKR.Update(context.Background(), existingSecret))
	rvWithLabel := existingSecret.ResourceVersion

	// when — PATCH with new credentials (sm_url/tokenurl still the original values, not matching the user-managed ones)
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "rotated-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — secret not touched at all
	secretAfter := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, rvWithLabel, secretAfter.ResourceVersion, "secret must not be written when user manages it")
	assert.Equal(t, "true", secretAfter.Labels[btpmgrcredentials.SkipReconciliationLabel], "skip-reconciliation label must be preserved")
	assert.Equal(t, []byte("https://user-managed-sm.url"), secretAfter.Data["sm_url"], "user sm_url must be preserved")
}

func TestUpdateBTPCredentials_SkipReconciliationLabel_ClusterIDDiffers_CredentialsUpdatedLabelAndClusterIDKept(t *testing.T) {
	// Secret has skip-reconciliation=true, clientid/sm_url/tokenurl match the incoming creds,
	// but cluster_id was changed out-of-band. KEB rotates the credentials while preserving the
	// unexpected cluster_id and keeping the skip-reconciliation label.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "initial-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"name": "testing-cluster", "region": "us-east-1"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// add skip-reconciliation label and change cluster_id out-of-band
	existingSecret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	existingSecret.Labels[btpmgrcredentials.SkipReconciliationLabel] = "true"
	existingSecret.Data["cluster_id"] = []byte("unexpected-cluster-id")
	require.NoError(t, suite.k8sSKR.Update(context.Background(), existingSecret))

	// when — PATCH with same clientid/url/sm_url but rotated clientsecret
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "rotated-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"user_id": "john.smith@email.com"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — credentials rotated, but cluster_id and label preserved
	secretAfter := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("rotated-secret"), secretAfter.Data["clientsecret"], "new clientsecret must be written")
	assert.Equal(t, []byte("unexpected-cluster-id"), secretAfter.Data["cluster_id"], "existing cluster_id must be preserved")
	assert.Equal(t, "true", secretAfter.Labels[btpmgrcredentials.SkipReconciliationLabel], "skip-reconciliation label must be kept")
}

func TestUpdateBTPCredentials_ParametersOnlyUpdate_SkipReconciliationLabelPreserved(t *testing.T) {
	// A parameters-only PATCH (no sm_operator_credentials in the request) must NOT run the BTP
	// credentials sync step, even though the instance has inherited credentials. The step would
	// otherwise strip a user's skip-reconciliation label. The step is gated on the request-level
	// RequestedBTPCredentialsUpdate flag, so a parameters-only update leaves the Secret untouched.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "initial-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"name": "testing-cluster", "region": "us-east-1"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// user sets the skip-reconciliation label on the Secret
	existingSecret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	existingSecret.Labels[btpmgrcredentials.SkipReconciliationLabel] = "true"
	require.NoError(t, suite.k8sSKR.Update(context.Background(), existingSecret))

	// when — parameters-only PATCH, no credentials in the request context
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"context": {},
			"parameters": {"machineType": "m5.2xlarge"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — the BTP sync step did not run: label preserved and credentials untouched
	secretAfter := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, "true", secretAfter.Labels[btpmgrcredentials.SkipReconciliationLabel], "skip-reconciliation label must be preserved on a parameters-only update")
	assert.Equal(t, []byte("initial-secret"), secretAfter.Data["clientsecret"], "credentials must not be rewritten on a parameters-only update")
}

func TestUpdateBTPCredentials_ProvisionedWithoutCredentials_UpdateDoesNotWriteSecret(t *testing.T) {
	// Instance provisioned WITHOUT sm_operator_credentials has no ServiceManagerClusterID. KEB does
	// not start managing the sap-btp-manager secret on update: a later credentials update succeeds
	// but writes no secret and generates no cluster ID.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	// provision without credentials
	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=361c511f-f939-4621-b228-d0fb79a1fe15&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {"name": "testing-cluster", "region": "us-east-1"}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.processKIMProvisioningByOperationID(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// cluster ID starts empty
	assert.Empty(t, suite.GetInstance(iid).InstanceDetails.ServiceManagerClusterID, "cluster ID must be empty when provisioned without credentials")

	// credentials update
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "secret-v1",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				}
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOpID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOpID, domain.Succeeded)

	// then — no cluster ID generated and no secret written
	assert.Empty(t, suite.GetInstance(iid).InstanceDetails.ServiceManagerClusterID, "update must not generate a cluster ID")
	secret := &corev1.Secret{}
	getErr := suite.k8sSKR.Get(context.Background(), client.ObjectKey{
		Namespace: btpmgrcredentials.BtpManagerSecretNamespace,
		Name:      btpmgrcredentials.BtpManagerSecretName,
	}, secret)
	assert.True(t, apierrors.IsNotFound(getErr), "no sap-btp-manager secret must be written for an instance provisioned without credentials")
}

func TestUpdateBTPCredentials_CredentialsAndPlanUpgrade(t *testing.T) {
	// Combined update: rotated credentials together with a plan upgrade. Both must take effect —
	// the SKR Secret is overwritten with the new credentials and the plan is changed in the DB.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "old-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster",
				"region": "eu-central-1"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.waitForRuntimeAndMakeItReady(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when — rotate clientsecret AND upgrade the plan in one request
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "6aae0ff3-89f7-4f12-86de-51466145422e",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "rotated-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOperationID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOperationID, domain.Succeeded)

	// then — plan upgraded in the DB
	gotInstance := suite.GetInstance(iid)
	assert.Equal(t, "6aae0ff3-89f7-4f12-86de-51466145422e", gotInstance.ServicePlanID)
	assert.Equal(t, "build-runtime-aws", gotInstance.ServicePlanName)

	// then — the SKR Secret holds the rotated clientsecret, no skip-reconciliation label
	secret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("rotated-secret"), secret.Data["clientsecret"])
	assert.NotEqual(t, "true", secret.Labels[btpmgrcredentials.SkipReconciliationLabel])

	// then — a plan update action is recorded
	actions, err := suite.db.Actions().ListActionsByInstanceID(iid)
	assert.NoError(t, err)
	var planActions int
	for _, a := range actions {
		if a.Type == pkg.PlanUpdateActionType {
			planActions++
		}
	}
	assert.Equal(t, 1, planActions, "expected exactly one plan update action")
}

func TestUpdateBTPCredentials_CredentialsAndSubaccountMove(t *testing.T) {
	// Combined update: rotated credentials together with a subaccount move (global account change).
	// Both must take effect — the SKR Secret is overwritten and the global account is changed.
	cfg := fixConfig()
	cfg.Broker.SubaccountMovementEnabled = true
	suite := NewBrokerSuiteTest(t, WithConfig(cfg))
	defer suite.TearDown()
	iid := uuid.New().String()

	resp := suite.CallAPI("PUT", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "old-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {
				"name": "testing-cluster",
				"region": "eu-central-1"
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	opID := suite.DecodeOperationID(resp)
	suite.waitForRuntimeAndMakeItReady(opID)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// when — rotate clientsecret AND move the subaccount to a new global account in one request
	resp = suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true&plan_id=7d55d31d-35ae-4438-bf13-6ffdfa107d9f&service_id=47c9dcbf-ff30-448e-ab36-d3bad66ba281", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"plan_id": "361c511f-f939-4621-b228-d0fb79a1fe15",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "rotated-secret",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				},
				"globalaccount_id": "new-g-account-id",
				"subaccount_id": "sub-id",
				"user_id": "john.smith@email.com"
			},
			"parameters": {}
		}`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	updateOperationID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(updateOperationID, domain.Succeeded)

	// then — global account moved in the DB
	gotInstance := suite.GetInstance(iid)
	assert.Equal(t, "new-g-account-id", gotInstance.GlobalAccountID)

	// then — the SKR Secret holds the rotated clientsecret, no skip-reconciliation label
	secret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("rotated-secret"), secret.Data["clientsecret"])
	assert.NotEqual(t, "true", secret.Labels[btpmgrcredentials.SkipReconciliationLabel])

	// then — a subaccount movement action is recorded
	actions, err := suite.db.Actions().ListActionsByInstanceID(iid)
	assert.NoError(t, err)
	var moveActions int
	for _, a := range actions {
		if a.Type == pkg.SubaccountMovementActionType {
			moveActions++
		}
	}
	assert.Equal(t, 1, moveActions, "expected exactly one subaccount movement action")
}

func TestUpdateBTPCredentials_DBAheadOfCluster_ResendReconcilesSecret(t *testing.T) {
	// Models the DB↔cluster divergence that the always-async behavior guards against: the DB holds
	// credentials B while the cluster-side secret still holds A (as if an earlier sync stored the
	// credentials in the DB but never reached the cluster). Resending the same credentials B must
	// create a 202 operation and reconcile the secret to B.
	suite := NewBrokerSuiteTest(t)
	defer suite.TearDown()
	iid := provisionInstanceWithInitialBTPCredentials(t, suite)

	// baseline — the cluster secret holds credential set A (clientsecret "old-secret")
	secret := suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	require.Equal(t, []byte("old-secret"), secret.Data["clientsecret"])

	// put the DB ahead of the cluster: store credential set B in the instance without touching the
	// cluster secret, simulating a previous update that persisted B but did not reach the cluster
	instance := suite.GetInstance(iid)
	require.NotNil(t, instance.Parameters.ErsContext.SMOperatorCredentials)
	instance.Parameters.ErsContext.SMOperatorCredentials.ClientSecret = "secret-B"
	_, err := suite.db.Instances().Update(*instance)
	require.NoError(t, err)

	// when — resend the credentials that are already in the DB (B)
	resp := suite.CallAPI("PATCH", fmt.Sprintf("oauth/cf-eu10/v2/service_instances/%s?accepts_incomplete=true", iid),
		`{
			"service_id": "47c9dcbf-ff30-448e-ab36-d3bad66ba281",
			"context": {
				"sm_operator_credentials": {
					"clientid": "cid",
					"clientsecret": "secret-B",
					"url": "https://token.url",
					"sm_url": "https://sm.url"
				}
			}
		}`)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	opID := suite.DecodeOperationID(resp)
	suite.WaitForOperationState(opID, domain.Succeeded)

	// then — the cluster secret is reconciled to B
	secret = suite.GetSKRSecret(btpmgrcredentials.BtpManagerSecretNamespace, btpmgrcredentials.BtpManagerSecretName)
	assert.Equal(t, []byte("secret-B"), secret.Data["clientsecret"], "the secret must be reconciled to the credentials stored in the DB")
}
