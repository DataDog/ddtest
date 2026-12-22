// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package gotesting

import (
	"reflect"
	"runtime"
	"testing"
)

func subtestSourceCallback(*testing.T) {}

func subtestSourceParent(*testing.T) {}

// A subtest whose callback is declared in another file than its parent, such
// as a shared helper's, reports its parent's suite and source; one declared in
// the parent's file keeps its own.
func TestSubtestSource(t *testing.T) {
	funcOf := func(fn any) *runtime.Func { return runtime.FuncForPC(reflect.ValueOf(fn).Pointer()) }
	callback := funcOf(subtestSourceCallback)
	sameFile := funcOf(subtestSourceParent)
	// quarantinedSubtestIdentity is declared in quarantine_process.go.
	otherFile := funcOf(quarantinedSubtestIdentity)
	parentAt := func(source *runtime.Func) *testExecutionMetadata {
		identity := newTestIdentity("consumer/module", "parent_test.go", "TestParent")
		identity.source = source
		return &testExecutionMetadata{identity: identity}
	}
	for _, tc := range []struct {
		name       string
		parent     *testExecutionMetadata
		callback   *runtime.Func
		wantSuite  string
		wantSource *runtime.Func
	}{
		{"parent in another file", parentAt(otherFile), callback, "parent_test.go", otherFile},
		{"parent in the callback's file", parentAt(sameFile), callback, "helper.go", callback},
		{"carrier in another file", &testExecutionMetadata{carrierSource: &testIdentity{SuiteName: "carrier_test.go", source: otherFile}}, callback, "carrier_test.go", otherFile},
		{"parent without a source", parentAt(nil), callback, "helper.go", callback},
		{"no parent", nil, callback, "helper.go", callback},
		{"no callback", parentAt(otherFile), nil, "helper.go", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			suite, source := subtestSource("helper.go", tc.callback, tc.parent)
			if suite != tc.wantSuite || source != tc.wantSource {
				t.Fatalf("subtestSource = %q, %v; want %q, %v", suite, source, tc.wantSuite, tc.wantSource)
			}
		})
	}
}

func TestProcessRetrySubtreeITRDecisionUsesTheResolvedUnskippableState(t *testing.T) {
	cfg := &processRetrySubtreeConfig{ITR: []processRetrySubtreeITR{
		{SuiteName: "a_test.go", TestName: "TestA/sub"},
		{SuiteName: "a_test.go", TestName: "TestB/sub", MissingLineCodeCoverage: true},
	}}
	for _, tc := range []struct {
		name, test            string
		directive             processRetrySubtreeDirective
		unskippable, coverage bool
		skip, forced          bool
	}{
		{name: "skippable", test: "TestA/sub", skip: true},
		{name: "unskippable runs", test: "TestA/sub", unskippable: true, forced: true},
		{name: "not selected", test: "TestC/sub", unskippable: true},
		{name: "attempt to fix", test: "TestA/sub", directive: processRetrySubtreeDirective{AttemptToFix: true}},
		{name: "modified", test: "TestA/sub", directive: processRetrySubtreeDirective{Modified: true}},
		{name: "missing coverage", test: "TestB/sub", coverage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg.ITRCoverageActive = tc.coverage
			skip, forced := cfg.itrDecision("a_test.go", tc.test, tc.directive, tc.unskippable)
			if skip != tc.skip || forced != tc.forced {
				t.Fatalf("itrDecision = (%t, %t), want (%t, %t)", skip, forced, tc.skip, tc.forced)
			}
		})
	}
}
