// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

package integrations

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tracer "github.com/DataDog/ddtest/ddto/internal/minitracer"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/constants"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/utils"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/utils/telemetry"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/ddtrace/ext"
)

// Test Suite

// Ensures that tslvTestSuite implements the TestSuite interface.
var _ TestSuite = (*tslvTestSuite)(nil)

// tslvTestSuite implements the DdTestSuite interface and represents a suite of tests within a module.
type tslvTestSuite struct {
	ciVisibilityCommon
	module      *tslvTestModule
	suiteID     uint64
	suiteIDText string // suiteID formatted once for test events
	name        string
	// service is the service of a suite that ddto recreates for a crashed
	// test process, which its tests take too; otherwise the tracer's.
	service string
	// outcomes records its tests' statuses as they close.
	outcomes suiteOutcomes
}

// The CI spec gives every level a test.status: when the framework reports
// none, a level fails if any of its children failed, and otherwise passes if
// any passed or else skips. dd-trace-go leaves suites and modules without one,
// so they derive it from their tests and suites as they close.

// suiteOutcomes records the outcomes of each of a suite's tests by name. Every
// run of a test that -count or -cpu repeats ends with its own final status,
// and each counts: one failed run fails the test. A retried run's earlier
// executions close without one, so once a test has a final status, its
// executions without one no longer count. A test that never has one, such as a
// benchmark, counts with the statuses of all its executions, except that a
// subtest's failure without one counts as a skip: its parent counts it.
type suiteOutcomes struct {
	mu     sync.Mutex
	byTest map[string]*testOutcome
}

type testOutcome struct {
	final, other statusFlags
	hasFinal     bool
}

// statusFlags records whether any of a set of executions passed or failed.
type statusFlags struct{ passed, failed bool }

func (f *statusFlags) add(status any) {
	f.passed = f.passed || status == constants.TestStatusPass
	f.failed = f.failed || status == constants.TestStatusFail
}

func (o *suiteOutcomes) observe(test string, status any, final bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	outcome := o.byTest[test]
	if outcome == nil {
		if o.byTest == nil {
			o.byTest = make(map[string]*testOutcome)
		}
		outcome = &testOutcome{}
		o.byTest[test] = outcome
	}
	switch {
	case final:
		outcome.hasFinal = true
		outcome.final.add(status)
	case status == constants.TestStatusFail && strings.Contains(test, "/"):
		// A subtest's failure fails its parent, whose final status already
		// counts it, and a retry of the parent may still turn that to pass.
		outcome.other.add(constants.TestStatusSkip)
	default:
		outcome.other.add(status)
	}
}

func (o *suiteOutcomes) status() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var suite statusFlags
	for _, outcome := range o.byTest {
		test := outcome.other
		if outcome.hasFinal {
			test = outcome.final
		}
		suite.passed = suite.passed || test.passed
		suite.failed = suite.failed || test.failed
	}
	return derivedStatus(suite.passed, suite.failed)
}

// moduleOutcomes records whether any of a module's suites passed or failed.
type moduleOutcomes struct{ passed, failed atomic.Bool }

func (o *moduleOutcomes) observe(status any) {
	switch status {
	case constants.TestStatusPass:
		o.passed.Store(true)
	case constants.TestStatusFail:
		o.failed.Store(true)
	}
}

func (o *moduleOutcomes) status() string { return derivedStatus(o.passed.Load(), o.failed.Load()) }

func derivedStatus(passed, failed bool) string {
	switch {
	case failed:
		return constants.TestStatusFail
	case passed:
		return constants.TestStatusPass
	}
	return constants.TestStatusSkip
}

// sealStatus gives c the derived status unless it already has one, and returns
// the status that c closes with.
func sealStatus(c *ciVisibilityCommon, derived string) any {
	if status, ok := c.GetTag(constants.TestStatus); ok {
		return status
	}
	setCIVisibilitySpanTag(c.span, constants.TestStatus, derived)
	return derived
}

// createTestSuite initializes a new test suite within a given module.
func createTestSuite(module *tslvTestModule, name string, defaults *tslvTestSuiteStartOptions) TestSuite {
	if module == nil {
		return nil
	}
	startTime := defaults.startTime

	operationName := "test_suite"
	if module.framework != "" {
		operationName = fmt.Sprintf("%s.%s", strings.ToLower(module.framework), operationName)
	}

	resourceName := name

	// Suite tags should include module and session tags so the backend can calculate the module and session fingerprint from the suite.
	suiteTags := append(slices.Clone(module.tags), ciVisibilityTag(constants.TestSuite, name))
	testOpts := append(fillCommonTags([]tracer.StartSpanOption{
		tracer.ResourceName(resourceName),
		tracer.SpanType(constants.SpanTypeTestSuite),
		tracer.StartTime(startTime),
	}), suiteTags...)
	if defaults.service != "" {
		testOpts = append(testOpts, tracer.Service(defaults.service))
	}

	span, ctx := tracer.StartSpanFromContext(context.Background(), operationName, testOpts...)
	suiteID := span.Context().SpanID()
	if defaults.id != 0 {
		suiteID = defaults.id
	}
	if module.session != nil {
		setCIVisibilitySpanTag(span, constants.TestSessionIDTag, strconv.FormatUint(module.session.sessionID, 10))
	}
	setCIVisibilitySpanTag(span, constants.TestModuleIDTag, strconv.FormatUint(module.moduleID, 10))
	setCIVisibilitySpanTag(span, constants.TestSuiteIDTag, strconv.FormatUint(suiteID, 10))

	suite := &tslvTestSuite{
		module:      module,
		suiteID:     suiteID,
		suiteIDText: strconv.FormatUint(suiteID, 10),
		name:        name,
		service:     defaults.service,
		ciVisibilityCommon: ciVisibilityCommon{
			startTime: startTime,
			tags:      suiteTags,
			span:      span,
			ctx:       ctx,
		},
	}

	// Ensure to close everything before CI visibility exits. In CI visibility mode, we try to never lose data.
	PushCiVisibilityCloseAction(func() { suite.Close() })
	if module.session != nil {
		module.session.cliRecord.Append(utils.CLISessionRecordLine{Kind: "suite", ID: suiteID, Module: module.moduleID, Name: name, Service: span.Service(), Start: startTime})
	}

	// Creating telemetry event created
	telemetry.EventCreated(module.framework, telemetry.SuiteEventType)
	return suite
}

// SuiteID returns the ID of the test suite.
func (t *tslvTestSuite) SuiteID() uint64 {
	return t.suiteID
}

// Name returns the name of the test suite.
func (t *tslvTestSuite) Name() string { return t.name }

// Module returns the module to which the test suite belongs.
func (t *tslvTestSuite) Module() TestModule { return t.module }

// Close closes the test suite with the given finish time.
func (t *tslvTestSuite) Close(options ...TestSuiteCloseOption) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	if t.closed {
		return
	}

	defaults := &tslvTestSuiteCloseOptions{}
	for _, opt := range options {
		opt(defaults)
	}

	if defaults.finishTime.IsZero() {
		defaults.finishTime = time.Now()
	}

	t.module.outcomes.observe(sealStatus(&t.ciVisibilityCommon, t.outcomes.status()))
	t.span.Finish(tracer.FinishTime(defaults.finishTime))
	t.closed = true
	if t.module.session != nil {
		t.module.session.cliRecord.Append(utils.CLISessionRecordLine{Kind: "suite_end", ID: t.suiteID})
	}

	// Creating telemetry event finished
	telemetry.EventFinished(t.module.framework, telemetry.SuiteEventType)
}

// SetError sets an error on the test suite and marks the module as having an error.
func (t *tslvTestSuite) SetError(options ...ErrorOption) {
	t.ciVisibilityCommon.SetError(options...)
	t.Module().SetTag(ext.Error, true)
}

// CreateTest creates a new test within the suite.
func (t *tslvTestSuite) CreateTest(name string, options ...TestStartOption) Test {
	// Options take the address of their configuration, which moves it to the
	// heap: testStartOptions allocates it only when options are given, and
	// tests start without any.
	defaults := testStartOptions(options)

	if defaults.startTime.IsZero() {
		defaults.startTime = time.Now()
	}

	return createTest(t, name, defaults.startTime)
}

// testStartOptions applies options to a configuration that it allocates only
// when there are options.
func testStartOptions(options []TestStartOption) tslvTestStartOptions {
	if len(options) == 0 {
		return tslvTestStartOptions{}
	}
	defaults := &tslvTestStartOptions{}
	for _, opt := range options {
		opt(defaults)
	}
	return *defaults
}
