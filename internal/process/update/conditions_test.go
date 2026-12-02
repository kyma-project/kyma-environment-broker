package update

import (
	"encoding/json"
	"testing"

	"github.com/kyma-project/kyma-environment-broker/internal"
	"github.com/kyma-project/kyma-environment-broker/internal/ptr"
	"github.com/stretchr/testify/assert"
)

func TestForParametersOrPlanChange(t *testing.T) {
	for name, tc := range map[string]struct {
		rawParameters json.RawMessage
		updatedPlanID string
		licenseType   *string
		expected      bool
	}{
		"credentials only - nil parameters":          {rawParameters: nil, updatedPlanID: "", expected: false},
		"credentials only - empty parameters":        {rawParameters: json.RawMessage(``), updatedPlanID: "", expected: false},
		"credentials only - empty object":            {rawParameters: json.RawMessage(`{}`), updatedPlanID: "", expected: false},
		"credentials only - object with whitespace":  {rawParameters: json.RawMessage("  {  }  "), updatedPlanID: "", expected: false},
		"parameters changed":                          {rawParameters: json.RawMessage(`{"machineType":"m6i.large"}`), updatedPlanID: "", expected: true},
		"plan changed, no parameters":                 {rawParameters: json.RawMessage(``), updatedPlanID: "new-plan-id", expected: true},
		"both parameters and plan changed":            {rawParameters: json.RawMessage(`{"machineType":"m6i.large"}`), updatedPlanID: "new-plan-id", expected: true},
		"license type present, no parameters or plan": {rawParameters: json.RawMessage(``), updatedPlanID: "", licenseType: ptr.String("CUSTOMER"), expected: true},
	} {
		t.Run(name, func(t *testing.T) {
			op := internal.Operation{UpdatedPlanID: tc.updatedPlanID}
			op.RawParameters = tc.rawParameters
			op.ProvisioningParameters.ErsContext.LicenseType = tc.licenseType
			assert.Equal(t, tc.expected, ForParametersOrPlanChange(op))
		})
	}
}
