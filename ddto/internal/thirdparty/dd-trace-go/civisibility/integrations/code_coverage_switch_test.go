package integrations

import (
	"os"
	"testing"

	assert "github.com/DataDog/ddtest/ddto/internal/testassert"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/constants"
	civisibilitynet "github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/utils/net"
)

// DD_CIVISIBILITY_CODE_COVERAGE_ENABLED can only turn off the code coverage
// that the backend's settings enable, as in dd-trace-java: the effective
// setting is the backend's code_coverage and the local switch. Test skipping
// and the coverage report upload keep their own settings.
func TestEnsureSettingsInitializationCodeCoverageEnvironmentOverride(t *testing.T) {
	for _, tc := range []struct {
		name           string
		remoteCoverage bool
		override       string
		overrideSet    bool
		want           bool
	}{
		{name: "unset keeps enabled remote coverage", remoteCoverage: true, want: true},
		{name: "unset keeps disabled remote coverage", want: false},
		{name: "false disables enabled remote coverage", remoteCoverage: true, override: "false", overrideSet: true, want: false},
		{name: "0 disables enabled remote coverage", remoteCoverage: true, override: "0", overrideSet: true, want: false},
		{name: "true keeps enabled remote coverage", remoteCoverage: true, override: "true", overrideSet: true, want: true},
		{name: "true does not enable disabled remote coverage", override: "true", overrideSet: true, want: false},
		{name: "invalid keeps enabled remote coverage", remoteCoverage: true, override: "invalid", overrideSet: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetCIVisibilityStateForTesting()
			t.Cleanup(resetCIVisibilityStateForTesting)
			t.Setenv(constants.CIVisibilityGitUploadEnabledEnvironmentVariable, "false")
			t.Setenv(constants.CIVisibilityCodeCoverageReportUploadEnabledEnvironmentVariable, "true")
			if tc.overrideSet {
				t.Setenv(constants.CIVisibilityCodeCoverageEnabledEnvironmentVariable, tc.override)
			} else {
				// Register restoration via t.Setenv, then unset so an exported
				// value from the caller's environment cannot leak into default cases.
				t.Setenv(constants.CIVisibilityCodeCoverageEnabledEnvironmentVariable, "")
				if err := os.Unsetenv(constants.CIVisibilityCodeCoverageEnabledEnvironmentVariable); err != nil {
					t.Fatal(err)
				}
			}

			newCIVisibilityClientWithServiceNameFunc = func(_ string) (civisibilitynet.Client, func()) {
				return &mockCIVisibilityClient{
					getSettings: func() (*civisibilitynet.SettingsResponseData, error) {
						return &civisibilitynet.SettingsResponseData{
							ItrEnabled:                  true,
							TestsSkipping:               true,
							CodeCoverage:                tc.remoteCoverage,
							CoverageReportUploadEnabled: true,
						}, nil
					},
				}, func() {}
			}
			uploadRepositoryChangesFunc = func() (int64, error) {
				t.Fatal("repository upload should not start when git upload is disabled")
				return 0, nil
			}

			ensureSettingsInitialization("service")

			assert.Equal(t, tc.want, ciVisibilitySettings.CodeCoverage)
			assert.True(t, ciVisibilitySettings.ItrEnabled)
			assert.True(t, ciVisibilitySettings.TestsSkipping)
			assert.True(t, ciVisibilitySettings.CoverageReportUploadEnabled)
		})
	}
}
