// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package integrations

import (
	"testing"

	"github.com/DataDog/ddtest/ddto/internal/testassert/require"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/constants"
)

func statusTag(c *ciVisibilityCommon) string {
	status, _ := c.span.Meta(constants.TestStatus)
	return status
}

// closeExecution closes one execution of a test, with the final status that
// the last execution of a Go test carries; benchmarks have none.
func closeExecution(suite TestSuite, name string, status TestResultStatus, final string) {
	test := suite.CreateTest(name)
	if final != "" {
		test.SetTag(constants.TestFinalStatus, final)
	}
	test.Close(status)
}

// The CI spec gives suites and modules their children's status when the
// framework reports none: fail if any failed, otherwise pass if any passed,
// otherwise skip. dd-trace-go sends both without a status.
func TestSuitesAndModulesDeriveTheirStatus(t *testing.T) {
	session := CreateTestSession()
	for _, tc := range []struct {
		name  string
		run   func(TestSuite)
		wants string
	}{
		{"a retried test that passes", func(suite TestSuite) {
			closeExecution(suite, "TestFlaky", ResultStatusFail, "")
			closeExecution(suite, "TestFlaky", ResultStatusPass, constants.TestStatusPass)
		}, constants.TestStatusPass},
		{"a final failure", func(suite TestSuite) {
			closeExecution(suite, "TestPasses", ResultStatusPass, constants.TestStatusPass)
			closeExecution(suite, "TestFails", ResultStatusFail, constants.TestStatusFail)
		}, constants.TestStatusFail},
		{"a quarantined failure", func(suite TestSuite) {
			closeExecution(suite, "TestPasses", ResultStatusPass, constants.TestStatusPass)
			closeExecution(suite, "TestQuarantined", ResultStatusFail, constants.TestStatusSkip)
		}, constants.TestStatusPass},
		{"a benchmark that fails", func(suite TestSuite) {
			closeExecution(suite, "BenchmarkFails", ResultStatusFail, "")
		}, constants.TestStatusFail},
		// -count and -cpu repeat a test in independent runs, each with its
		// own final status, unlike a retry: one failed run fails it.
		{"a repeated test that fails once", func(suite TestSuite) {
			closeExecution(suite, "TestRepeated", ResultStatusFail, constants.TestStatusFail)
			closeExecution(suite, "TestRepeated", ResultStatusPass, constants.TestStatusPass)
		}, constants.TestStatusFail},
		{"a repeated benchmark that fails once", func(suite TestSuite) {
			closeExecution(suite, "BenchmarkRepeated", ResultStatusFail, "")
			closeExecution(suite, "BenchmarkRepeated", ResultStatusPass, "")
		}, constants.TestStatusFail},
		// A subtest without a final status fails its parent, whose final
		// status counts it.
		{"a subtest that fails before its parent's retry passes", func(suite TestSuite) {
			closeExecution(suite, "TestParent/sub", ResultStatusFail, "")
			closeExecution(suite, "TestParent", ResultStatusFail, "")
			closeExecution(suite, "TestParent/sub", ResultStatusPass, "")
			closeExecution(suite, "TestParent", ResultStatusPass, constants.TestStatusPass)
		}, constants.TestStatusPass},
		{"a subtest that fails with its parent", func(suite TestSuite) {
			closeExecution(suite, "TestParent/sub", ResultStatusFail, "")
			closeExecution(suite, "TestParent", ResultStatusFail, constants.TestStatusFail)
		}, constants.TestStatusFail},
		{"a sub-benchmark that fails with its benchmark", func(suite TestSuite) {
			closeExecution(suite, "BenchmarkParent/sub", ResultStatusFail, "")
			closeExecution(suite, "BenchmarkParent", ResultStatusFail, "")
		}, constants.TestStatusFail},
		{"a repeated test whose retries pass", func(suite TestSuite) {
			closeExecution(suite, "TestFlaky", ResultStatusFail, "")
			closeExecution(suite, "TestFlaky", ResultStatusPass, constants.TestStatusPass)
			closeExecution(suite, "TestFlaky", ResultStatusPass, constants.TestStatusPass)
		}, constants.TestStatusPass},
		{"only skips", func(suite TestSuite) {
			closeExecution(suite, "TestSkips", ResultStatusSkip, constants.TestStatusSkip)
		}, constants.TestStatusSkip},
		{"no tests", func(TestSuite) {}, constants.TestStatusSkip},
	} {
		t.Run(tc.name, func(t *testing.T) {
			module := session.GetOrCreateModule(tc.name).(*tslvTestModule)
			suite := module.GetOrCreateSuite("suite").(*tslvTestSuite)
			tc.run(suite)
			module.Close()
			require.Equal(t, tc.wants, statusTag(&suite.ciVisibilityCommon))
			require.Equal(t, tc.wants, statusTag(&module.ciVisibilityCommon))
		})
	}
}

// A module passes when one suite passes and another has nothing to report,
// and a suite keeps a status that it was given.
func TestModulesDeriveTheirStatusFromTheirSuites(t *testing.T) {
	session := CreateTestSession()
	module := session.GetOrCreateModule("mixed").(*tslvTestModule)
	closeExecution(module.GetOrCreateSuite("passes"), "TestPasses", ResultStatusPass, constants.TestStatusPass)
	module.GetOrCreateSuite("empty")
	module.Close()
	require.Equal(t, constants.TestStatusPass, statusTag(&module.ciVisibilityCommon))

	module = session.GetOrCreateModule("explicit").(*tslvTestModule)
	suite := module.GetOrCreateSuite("skipped").(*tslvTestSuite)
	suite.SetTag(constants.TestStatus, constants.TestStatusSkip)
	closeExecution(suite, "TestFails", ResultStatusFail, constants.TestStatusFail)
	module.Close()
	require.Equal(t, constants.TestStatusSkip, statusTag(&suite.ciVisibilityCommon))
	require.Equal(t, constants.TestStatusSkip, statusTag(&module.ciVisibilityCommon))
}

// A delayed test finishes its span only when the session closes, after its
// suite, and a crash sets the final status only as the span finishes: both
// still count when their suite closes.
func TestLateFinishingTestsCountForTheirSuite(t *testing.T) {
	session := CreateTestSession()

	module := session.GetOrCreateModule("crash").(*tslvTestModule)
	suite := module.GetOrCreateSuite("suite").(*tslvTestSuite)
	closeExecution(suite, "TestPasses", ResultStatusPass, constants.TestStatusPass)
	require.True(t, suite.CreateTest("TestRunning").(*tslvTest).failForCrash("panic", "boom", ""))
	module.Close()
	require.Equal(t, constants.TestStatusFail, statusTag(&suite.ciVisibilityCommon))

	SetGlobalEventFinishHook(func([]any) {})
	t.Cleanup(func() {
		SetGlobalEventFinishHook(nil)
		finishedTestsMutex.Lock()
		finishedTests = nil
		finishedTestsMutex.Unlock()
	})
	module = session.GetOrCreateModule("delayed").(*tslvTestModule)
	suite = module.GetOrCreateSuite("suite").(*tslvTestSuite)
	closeExecution(suite, "TestFails", ResultStatusFail, constants.TestStatusFail)
	module.Close()
	require.Equal(t, constants.TestStatusFail, statusTag(&suite.ciVisibilityCommon))
	require.Equal(t, constants.TestStatusFail, statusTag(&module.ciVisibilityCommon))
}
