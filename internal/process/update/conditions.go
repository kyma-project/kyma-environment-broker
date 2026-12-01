package update

import "github.com/kyma-project/kyma-environment-broker/internal"

func WhenSMOperatorCredentialsProvided(op internal.Operation) bool {
	return op.ProvisioningParameters.ErsContext.SMOperatorCredentials != nil
}
