// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package utils

import "testing"

// A file that Bazel generates is reported under the package that generates it,
// whatever its configuration segment, so its code owners match it.
func TestSourcePathOfBazelOutput(t *testing.T) {
	for input, want := range map[string]string{
		"bazel-out/k8-fastbuild/bin/pkg/api/api.pb.go":      "pkg/api/api.pb.go",
		"bazel-out/darwin_arm64-opt-ST-1a2b/bin/pkg/gen.go": "pkg/gen.go",
		"bazel-out/cfg/bin/pkg/gen.go":                      "pkg/gen.go",
		"bazel-out/k8-fastbuild/genfiles/pkg/gen.go":        "bazel-out/k8-fastbuild/genfiles/pkg/gen.go",
		"bazel-out/k8-fastbuild/bin/":                       "bazel-out/k8-fastbuild/bin/",
		"bazel-out//bin/pkg/gen.go":                         "bazel-out//bin/pkg/gen.go",
		"pkg/bazel-out/k8-fastbuild/bin/gen.go":             "pkg/bazel-out/k8-fastbuild/bin/gen.go",
		"pkg/source_test.go":                                "pkg/source_test.go",
	} {
		if got := sourcePathOfBazelOutput(input); got != want {
			t.Errorf("sourcePathOfBazelOutput(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestFuncPackagePath(t *testing.T) {
	for name, want := range map[string]string{
		"example.com/pkg.TestA":              "example.com/pkg",
		"example.com/pkg_test.TestA.func1":   "example.com/pkg_test",
		"example.com/a.b/pkg.(*Suite).TestA": "example.com/a.b/pkg",
		"example.com/pkg%2eext/sub.TestA":    "example.com/pkg%2eext/sub",
		"main.main":                          "main",
		"nodot":                              "",
	} {
		if got := FuncPackagePath(name); got != want {
			t.Errorf("FuncPackagePath(%q) = %q, want %q", name, got, want)
		}
	}
}
