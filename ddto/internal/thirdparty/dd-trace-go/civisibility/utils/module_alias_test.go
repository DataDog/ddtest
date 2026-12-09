// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package utils

import "testing"

// rules_test_optimization names a label-derived test package after the
// package under test; the external test package keeps its suffix.
func TestAliasModule(t *testing.T) {
	alias := parseModuleAlias("example.com/pkg/pkg_test__raw_go_test=example.com/pkg")
	for module, want := range map[string]string{
		"example.com/pkg/pkg_test__raw_go_test":      "example.com/pkg",
		"example.com/pkg/pkg_test__raw_go_test_test": "example.com/pkg_test",
		"example.com/pkg":                            "example.com/pkg",
		"example.com/pkg/pkg_test__raw_go_test2":     "example.com/pkg/pkg_test__raw_go_test2",
		"example.com/other":                          "example.com/other",
	} {
		if got := aliasModule(module, alias); got != want {
			t.Errorf("aliasModule(%q) = %q, want %q", module, got, want)
		}
	}
	for _, value := range []string{"", "example.com/a", "example.com/a=", "=example.com/b"} {
		if got := aliasModule("example.com/a", parseModuleAlias(value)); got != "example.com/a" {
			t.Errorf("alias %q renamed the module to %q", value, got)
		}
	}
}
