package update

import (
	"bytes"
	"encoding/json"

	"github.com/kyma-project/kyma-environment-broker/internal"
)

// WhenSMOperatorCredentialsProvided reports whether the update request itself supplied
// sm_operator_credentials. It gates on the request-level flag rather than the credentials
// inherited from the stored context, so a parameters-only update does not run the sync step.
func WhenSMOperatorCredentialsProvided(op internal.Operation) bool {
	return op.RequestedBTPCredentialsUpdate
}

// ForParametersOrPlanChange runs a step only when the update changes runtime parameters, the plan,
// or the license type (which drives the Runtime egress filter). A credentials-only update (no
// parameters, no plan change, no license type change) skips these steps — only the initialisation
// and BTP operator credentials sync steps run.
func ForParametersOrPlanChange(op internal.Operation) bool {
	return op.UpdatedPlanID != "" ||
		licenseTypeChanged(op.PreviousParameters.ErsContext.LicenseType, op.ProvisioningParameters.ErsContext.LicenseType) ||
		hasParameters(op.RawParameters)
}

// licenseTypeChanged reports whether the license type differs between the previous and the current
// operation parameters. A license type that was sent in the request but matches the stored value is
// not a change, so it must not trigger the runtime steps.
func licenseTypeChanged(previous, current *string) bool {
	if previous == nil && current == nil {
		return false
	}
	if previous == nil || current == nil {
		return true
	}
	return *previous != *current
}

// hasParameters reports whether the raw update parameters contain any field.
// Empty, absent, or an empty JSON object ("{}") count as no parameters.
func hasParameters(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		// not an object we can interpret as empty — treat as having parameters
		return true
	}
	return len(fields) > 0
}
