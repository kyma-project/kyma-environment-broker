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
		rawParameters       json.RawMessage
		updatedPlanID       string
		licenseType         *string
		previousLicenseType *string
		expected            bool
	}{
		"credentials only - nil parameters":          {rawParameters: nil, updatedPlanID: "", expected: false},
		"credentials only - empty parameters":        {rawParameters: json.RawMessage(``), updatedPlanID: "", expected: false},
		"credentials only - empty object":            {rawParameters: json.RawMessage(`{}`), updatedPlanID: "", expected: false},
		"credentials only - object with whitespace":  {rawParameters: json.RawMessage("  {  }  "), updatedPlanID: "", expected: false},
		"parameters changed":                          {rawParameters: json.RawMessage(`{"machineType":"m6i.large"}`), updatedPlanID: "", expected: true},
		"plan changed, no parameters":                 {rawParameters: json.RawMessage(``), updatedPlanID: "new-plan-id", expected: true},
		"both parameters and plan changed":            {rawParameters: json.RawMessage(`{"machineType":"m6i.large"}`), updatedPlanID: "new-plan-id", expected: true},
		"license type set for the first time":         {rawParameters: json.RawMessage(``), updatedPlanID: "", previousLicenseType: nil, licenseType: ptr.String("CUSTOMER"), expected: true},
		"license type changed":                        {rawParameters: json.RawMessage(``), updatedPlanID: "", previousLicenseType: ptr.String("PARTNER"), licenseType: ptr.String("CUSTOMER"), expected: true},
		"license type cleared":                        {rawParameters: json.RawMessage(``), updatedPlanID: "", previousLicenseType: ptr.String("CUSTOMER"), licenseType: nil, expected: true},
		"license type sent but unchanged":             {rawParameters: json.RawMessage(``), updatedPlanID: "", previousLicenseType: ptr.String("CUSTOMER"), licenseType: ptr.String("CUSTOMER"), expected: false},
		"license type absent before and after":        {rawParameters: json.RawMessage(``), updatedPlanID: "", previousLicenseType: nil, licenseType: nil, expected: false},
	} {
		t.Run(name, func(t *testing.T) {
			op := internal.Operation{UpdatedPlanID: tc.updatedPlanID}
			op.RawParameters = tc.rawParameters
			op.ProvisioningParameters.ErsContext.LicenseType = tc.licenseType
			op.PreviousParameters.ErsContext.LicenseType = tc.previousLicenseType
			assert.Equal(t, tc.expected, ForParametersOrPlanChange(op))
		})
	}
}
