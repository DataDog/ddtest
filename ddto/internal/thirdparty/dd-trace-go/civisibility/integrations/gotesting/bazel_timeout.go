// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package gotesting

import (
	"flag"
	"os"
	"strconv"
	"time"

	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/log"
)

// BazelTimeoutReserveEnvironmentVariable overrides, in whole seconds, how long
// before Bazel's TEST_TIMEOUT testing's own timeout fires; 0 leaves Go's
// timeout as rules_go sets it.
//
// rules_go sets -test.timeout to TEST_TIMEOUT, the moment Bazel ends the test.
// A local run has a grace period after Bazel's SIGTERM, in which Go's timeout
// fires and Mini writes the results of the tests that finished. A remote
// executor such as Buildbarn kills the test at TEST_TIMEOUT without one, and
// Bazel's clock starts before the binary does, so Go's timeout never fires and
// every result of the binary is lost. Mini moves Go's timeout earlier instead.
const BazelTimeoutReserveEnvironmentVariable = "DD_TEST_OPTIMIZATION_TIMEOUT_RESERVE_SECONDS"

// Read as the package initializes, before a consumer's TestMain can change them.
var (
	bazelTestTimeout           = os.Getenv("TEST_TIMEOUT")
	bazelTestOutputs           = os.Getenv("TEST_UNDECLARED_OUTPUTS_DIR")
	bazelTimeoutReserveSetting = os.Getenv(BazelTimeoutReserveEnvironmentVariable)
)

// The default reserve is a twentieth of the budget, from 5 to 30 seconds, and
// never more than a quarter of it, so that a short timeout keeps most of its
// time: 55 of Bazel's short 60 seconds, 285 of its moderate 300, 870 of its
// long 900 and 3570 of its eternal 3600.
const (
	minBazelTimeoutReserve = 5 * time.Second
	maxBazelTimeoutReserve = 30 * time.Second
)

// bazelTimeoutReserve returns how long before the end of a Bazel test's budget
// its testing timeout fires, from the override when it is a valid number of
// seconds. A reserve never exceeds half the budget.
func bazelTimeoutReserve(budget time.Duration, override string) time.Duration {
	if override != "" {
		if seconds, err := strconv.ParseInt(override, 10, 64); err == nil && seconds >= 0 &&
			seconds <= int64((1<<63-1)/time.Second) {
			return min(time.Duration(seconds)*time.Second, budget/2)
		}
		log.Debug("civisibility: invalid %s=%q; using the default timeout reserve", BazelTimeoutReserveEnvironmentVariable, override)
	}
	return min(max(budget/20, minBazelTimeoutReserve), maxBazelTimeoutReserve, budget/4)
}

// bazelTestBudget returns a Bazel test's TEST_TIMEOUT, or false outside a
// Bazel test or for a malformed, nonpositive or overflowing value.
func bazelTestBudget(timeout, outputs string) (time.Duration, bool) {
	seconds, err := strconv.ParseInt(timeout, 10, 64)
	if outputs == "" || err != nil || seconds <= 0 || seconds > int64((1<<63-1)/time.Second) {
		return 0, false
	}
	return time.Duration(seconds) * time.Second, true
}

// bazelTestingTimeout returns the -test.timeout that ends a Bazel test's run
// its reserve before TEST_TIMEOUT, counted from the binary's start because
// Bazel counts the preparation before M.Run and Go does not. It returns false
// when the test has no Bazel budget or no reserve.
func bazelTestingTimeout(start, now time.Time, timeout, outputs, override string) (time.Duration, bool) {
	budget, ok := bazelTestBudget(timeout, outputs)
	if !ok {
		return 0, false
	}
	reserve := bazelTimeoutReserve(budget, override)
	if reserve <= 0 {
		return 0, false
	}
	// A preparation that used the whole budget still gets the alarm, at once.
	return max(start.Add(budget-reserve).Sub(now), time.Millisecond), true
}

// lowerTestingTimeoutForBazel moves testing's timeout to the reserve before
// TEST_TIMEOUT. The M.Run hook calls it last, after Mini's start-up and its
// requests, because testing arms its alarm with a duration right after the
// hook returns: one computed earlier would fire late by the start-up's length.
// It only lowers the timeout: a test that sets a shorter one keeps it.
// testing's own alarm then fires, with its usual panic and goroutine dump, and
// Mini's timeout hook writes the results of the tests that finished.
func lowerTestingTimeoutForBazel(now time.Time) {
	want, ok := bazelTestingTimeout(retryBinaryStarted, now, bazelTestTimeout, bazelTestOutputs, bazelTimeoutReserveSetting)
	if !ok {
		return
	}
	timeoutFlag := flag.Lookup("test.timeout")
	if timeoutFlag == nil {
		return
	}
	// M.Run parses the command line right after this hook: parse it first so
	// that a -test.timeout argument is compared rather than applied afterwards.
	if !flag.Parsed() {
		flag.Parse()
	}
	getter, ok := timeoutFlag.Value.(flag.Getter)
	if !ok {
		return
	}
	current, ok := getter.Get().(time.Duration)
	if !ok || current > 0 && current <= want {
		return
	}
	if err := timeoutFlag.Value.Set(want.String()); err != nil {
		log.Debug("civisibility: could not lower the test timeout to %s: %s", want, err.Error())
		return
	}
	log.Debug("civisibility: test timeout lowered from %s to %s, before Bazel's TEST_TIMEOUT", current, want)
}
