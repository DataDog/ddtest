// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package gotesting

import (
	"reflect"
	"runtime"
	"testing"

	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/utils"
)

// The linker escapes a package path in symbol names, where top-level tests
// take their module from, as cmd/internal/objabi.PathToPrefix does.
func TestSymbolPackagePath(t *testing.T) {
	for path, want := range map[string]string{
		"example.com/pkg":      "example.com/pkg",
		"example.com/a.b":      "example.com/a%2eb",
		"example.com/v1.2/pkg": "example.com/v1.2/pkg",
		"example.com/a b":      "example.com/a%20b",
		"example.com/a%b":      "example.com/a%25b",
		"example.com/a\"b":     "example.com/a%22b",
		"example.com/café":     "example.com/caf%c3%a9",
	} {
		if got := symbolPackagePath(path); got != want {
			t.Errorf("symbolPackagePath(%q) = %q, want %q", path, got, want)
		}
	}
}

type testifyModuleFixture struct{}

// A suite's methods report the module that this package's top-level tests do.
func TestTestifyModuleMatchesTopLevelTests(t *testing.T) {
	pc := reflect.ValueOf(TestTestifyModuleMatchesTopLevelTests).Pointer()
	module, _ := utils.GetModuleAndSuiteName(pc)
	if got := testifyModule(reflect.TypeOf(testifyModuleFixture{}).PkgPath()); got != module {
		t.Fatalf("testifyModule = %q, top-level tests report %q (%s)", got, module, runtime.FuncForPC(pc).Name())
	}
}
