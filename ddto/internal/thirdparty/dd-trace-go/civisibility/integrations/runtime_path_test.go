// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package integrations

import "testing"

// rules_go compiles a cgo package from copies of its files that record only
// their base names: a bare name of the test's own package is placed in the
// test's Bazel package, and anything else is kept.
func TestPackageQualifiedRuntimePath(t *testing.T) {
	for _, tc := range []struct {
		name, runtimePath, funcName, target, want string
	}{
		{"bare cgo file", "cgo_test.go", "example.com/repo/pkg/native.TestCgo", "//pkg/native:native_test", "pkg/native/cgo_test.go"},
		{"external test package", "cgo_test.go", "example.com/repo/pkg/native_test.TestCgo", "//pkg/native:native_test", "pkg/native/cgo_test.go"},
		{"canonical main repository", "cgo_test.go", "example.com/repo/pkg/native.TestCgo", "@@//pkg/native:native_test", "pkg/native/cgo_test.go"},
		{"escaped package path", "cgo_test.go", "example.com/repo/pkg/na%2etive.TestCgo", "//pkg/na.tive:t", "pkg/na.tive/cgo_test.go"},
		{"path already recorded", "pkg/native/cgo_test.go", "example.com/repo/pkg/native.TestCgo", "//pkg/native:native_test", "pkg/native/cgo_test.go"},
		{"not a Go file", "cgo_test.c", "example.com/repo/pkg/native.TestCgo", "//pkg/native:native_test", "cgo_test.c"},
		{"another package", "helper.go", "example.com/repo/pkg/other.Helper", "//pkg/native:native_test", "helper.go"},
		{"outside Bazel", "cgo_test.go", "example.com/repo/pkg/native.TestCgo", "", "cgo_test.go"},
		{"external repository", "cgo_test.go", "example.com/repo/pkg/native.TestCgo", "@other//pkg/native:t", "cgo_test.go"},
		{"root package", "cgo_test.go", "example.com/repo.TestCgo", "//:repo_test", "cgo_test.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := packageQualifiedRuntimePath(tc.runtimePath, tc.funcName, tc.target); got != tc.want {
				t.Fatalf("packageQualifiedRuntimePath(%q, %q, %q) = %q, want %q", tc.runtimePath, tc.funcName, tc.target, got, tc.want)
			}
		})
	}
}
