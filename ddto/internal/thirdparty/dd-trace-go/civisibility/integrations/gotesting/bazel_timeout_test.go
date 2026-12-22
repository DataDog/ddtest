// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package gotesting

import (
	"flag"
	"testing"
	"time"
)

func TestBazelTimeoutReserve(t *testing.T) {
	for _, tc := range []struct {
		budget   time.Duration
		override string
		want     time.Duration
	}{
		// Bazel's short, moderate, long and eternal timeouts.
		{60 * time.Second, "", 5 * time.Second},
		{300 * time.Second, "", 15 * time.Second},
		{900 * time.Second, "", 30 * time.Second},
		{3600 * time.Second, "", 30 * time.Second},
		// A short budget keeps three quarters of itself.
		{8 * time.Second, "", 2 * time.Second},
		{8 * time.Second, "3", 3 * time.Second},
		{60 * time.Second, "0", 0},
		{60 * time.Second, "45", 30 * time.Second},
		{60 * time.Second, "-1", 5 * time.Second},
		{60 * time.Second, "5s", 5 * time.Second},
		{60 * time.Second, "9223372037", 5 * time.Second},
	} {
		if got := bazelTimeoutReserve(tc.budget, tc.override); got != tc.want {
			t.Errorf("bazelTimeoutReserve(%s, %q) = %s, want %s", tc.budget, tc.override, got, tc.want)
		}
	}
}

func TestBazelTestingTimeout(t *testing.T) {
	start := time.Unix(1000, 0)
	for _, tc := range []struct {
		name                       string
		now                        time.Time
		timeout, outputs, override string
		want                       time.Duration
		ok                         bool
	}{
		{"counts the preparation before M.Run", start.Add(2 * time.Second), "300", "/outputs", "", 283 * time.Second, true},
		{"uses the override", start, "300", "/outputs", "60", 240 * time.Second, true},
		{"fires at once after a long preparation", start.Add(299 * time.Second), "300", "/outputs", "", time.Millisecond, true},
		{"without a reserve", start, "300", "/outputs", "0", 0, false},
		{"outside a Bazel test", start, "300", "", "", 0, false},
		{"without a budget", start, "", "/outputs", "", 0, false},
		{"with a malformed budget", start, "300s", "/outputs", "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := bazelTestingTimeout(start, tc.now, tc.timeout, tc.outputs, tc.override)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("bazelTestingTimeout = %s, %t; want %s, %t", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// lowerTestingTimeoutForBazel only lowers testing's timeout, the flag rules_go
// sets to TEST_TIMEOUT, and leaves it alone outside a Bazel test.
func TestLowerTestingTimeoutForBazel(t *testing.T) {
	timeoutFlag := flag.Lookup("test.timeout")
	if timeoutFlag == nil {
		t.Fatal("testing registered no test.timeout flag")
	}
	original := timeoutFlag.Value.String()
	settings := []*string{&bazelTestTimeout, &bazelTestOutputs, &bazelTimeoutReserveSetting}
	saved := make([]string, len(settings))
	for i, setting := range settings {
		saved[i] = *setting
	}
	t.Cleanup(func() {
		_ = timeoutFlag.Value.Set(original)
		for i, setting := range settings {
			*setting = saved[i]
		}
	})
	now := retryBinaryStarted
	for _, tc := range []struct {
		name, timeout, outputs, current, want string
	}{
		{"lowers TEST_TIMEOUT", "300", "/outputs", "5m0s", "4m45s"},
		{"sets an unlimited timeout", "300", "/outputs", "0s", "4m45s"},
		{"keeps a shorter timeout", "300", "/outputs", "1m0s", "1m0s"},
		{"leaves it alone outside Bazel", "300", "", "5m0s", "5m0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bazelTestTimeout, bazelTestOutputs, bazelTimeoutReserveSetting = tc.timeout, tc.outputs, ""
			if err := timeoutFlag.Value.Set(tc.current); err != nil {
				t.Fatal(err)
			}
			lowerTestingTimeoutForBazel(now)
			if got := timeoutFlag.Value.String(); got != tc.want {
				t.Fatalf("test.timeout = %s, want %s", got, tc.want)
			}
		})
	}
}
