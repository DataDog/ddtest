// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

package utils

import (
	"bytes"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/env"
)

var (
	// ignoredFunctionsFromStackTrace array with functions we want to ignore on the final stacktrace (because doesn't add anything useful)
	ignoredFunctionsFromStackTrace = []string{"runtime.gopanic", "runtime.panicmem", "runtime.sigpanic"}
)

// GetModuleAndSuiteName extracts the module name and suite name from a given program counter (pc).
// This function utilizes runtime.FuncForPC to retrieve the full function name associated with the
// program counter, then splits the string to separate the package name from the function name.
//
// Example 1:
//
//	Input:  github.com/DataDog/dd-sdk-go-testing.TestRun
//	Output:
//	   module: github.com/DataDog/dd-sdk-go-testing
//	   suite:  testing_test.go
//
// Example 2:
//
//	Input:  github.com/DataDog/dd-sdk-go-testing.TestRun.func1
//	Output:
//	   module: github.com/DataDog/dd-sdk-go-testing
//	   suite:  testing_test.go
//
// Parameters:
//
//	pc - The program counter for which the module and suite name should be retrieved.
//
// Returns:
//
//	module - The module name extracted from the full function name.
//	suite  - The base name of the file where the function is located.
func GetModuleAndSuiteName(pc uintptr) (module string, suite string) {
	if cached, ok := moduleAndSuiteNames.Load(pc); ok {
		names := cached.(moduleAndSuiteName)
		return names.module, names.suite
	}
	funcValue := runtime.FuncForPC(pc)
	file, _ := funcValue.FileLine(funcValue.Entry())
	module, suite = AliasModule(FuncPackagePath(funcValue.Name())), filepath.Base(file)
	moduleAndSuiteNames.Store(pc, moduleAndSuiteName{module: module, suite: suite})
	return module, suite
}

// FuncPackagePath returns the package path of a function's symbol name, as the
// linker escapes it.
func FuncPackagePath(funcFullName string) string {
	lastSlash := max(strings.LastIndexByte(funcFullName, '/'), 0)
	firstDot := strings.IndexByte(funcFullName[lastSlash:], '.')
	if firstDot < 0 {
		return ""
	}
	return funcFullName[:lastSlash+firstDot]
}

// GoModuleAliasEnvironmentVariable names a test binary's package for the
// module that its tests report, as "<from>=<to>" in the linker's symbol form.
// rules_go derives a test's import path from its label when the test embeds no
// library, so its tests would report a package that no backend catalog knows;
// rules_test_optimization sets this to the import path of the package under
// test instead.
const GoModuleAliasEnvironmentVariable = "DD_TEST_OPTIMIZATION_GO_MODULE_ALIAS"

// AliasModule returns the module that a test of the given package reports: the
// alias's target for its source package, with "_test" kept for the external
// test package, and the package itself otherwise.
func AliasModule(module string) string {
	return aliasModule(module, goModuleAlias())
}

type moduleAlias struct{ from, to string }

// goModuleAlias reads the alias once; a value without both sides sets none.
var goModuleAlias = sync.OnceValue(func() moduleAlias {
	return parseModuleAlias(env.Get(GoModuleAliasEnvironmentVariable))
})

func parseModuleAlias(value string) moduleAlias {
	from, to, _ := strings.Cut(value, "=")
	if from == "" || to == "" {
		return moduleAlias{}
	}
	return moduleAlias{from: from, to: to}
}

func aliasModule(module string, alias moduleAlias) string {
	switch {
	case alias.from == "":
		return module
	case module == alias.from:
		return alias.to
	case module == alias.from+"_test":
		return alias.to + "_test"
	}
	return module
}

// moduleAndSuiteNames caches GetModuleAndSuiteName by program counter: every
// t.Run of the same function resolves the same names. Entries are bounded by
// the functions in the binary.
var moduleAndSuiteNames sync.Map // uintptr -> moduleAndSuiteName

type moduleAndSuiteName struct{ module, suite string }

// GetStacktrace retrieves the current stack trace, skipping a specified number of frames.
//
// This function captures the stack trace of the current goroutine, formats it, and returns it as a string.
// It uses runtime.Callers to capture the program counters of the stack frames and runtime.CallersFrames
// to convert these program counters into readable frames. The stack trace is formatted to include the function
// name, file name, and line number of each frame.
//
// Parameters:
//
//	skip - The number of stack frames to skip before capturing the stack trace.
//
// Returns:
//
//	A string representation of the current stack trace, with each frame on a new line.
func GetStacktrace(skip int) string {
	pcs := make([]uintptr, 256)
	total := runtime.Callers(skip+2, pcs)
	frames := runtime.CallersFrames(pcs[:total])
	buffer := new(bytes.Buffer)
	for {
		if frame, ok := frames.Next(); ok {
			// let's check if we need to ignore this frame
			if slices.Contains(ignoredFunctionsFromStackTrace, frame.Function) {
				continue
			}
			// writing frame to the buffer
			_, _ = fmt.Fprintf(buffer, "%s\n\t%s:%d\n", frame.Function, frame.File, frame.Line)
		} else {
			break
		}

	}
	return buffer.String()
}
