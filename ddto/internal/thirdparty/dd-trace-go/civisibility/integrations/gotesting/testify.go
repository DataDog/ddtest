// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

package gotesting

import (
	"fmt"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/utils"
)

// TestifyTest is a struct that stores the information about a test method from a Testify suite.
type TestifyTest struct {
	methodName string
	suiteName  string
	moduleName string
	methodFunc *runtime.Func
	suite      reflect.Type
}

// moduleAndSuite returns the suite's module and suite names, or the given
// names for a test outside a Testify suite.
func (t *TestifyTest) moduleAndSuite(moduleName, suiteName string) (string, string) {
	if t == nil {
		return moduleName, suiteName
	}
	return t.moduleName, t.suiteName
}

var (
	// testifyTestsByParentT is a map that stores the TestifyTest structs for each parent T.
	testifyTestsByParentT = map[unsafe.Pointer][]TestifyTest{}
	// Resolved method identities survive the end of suite.Run until their T
	// finishes, so parallel descendants retain the same source attribution.
	testifyTestsByT = map[unsafe.Pointer]*TestifyTest{}

	// testifyTestsByParentTMutex protects suite scopes and resolved T bindings.
	testifyTestsByParentTMutex sync.RWMutex
)

// getTestifyTest returns the TestifyTest struct for the given *testing.T.
// Tests skip the lookup until a suite registers. The parent walk uses the
// validated testing offsets, like the other private field accesses; reflection
// remains the fallback for unsupported testing layouts.
func getTestifyTest(t *testing.T) *TestifyTest {
	if !testifySuitesRegistered.Load() {
		return nil
	}
	layout := getTestingInternalsLayout()
	if layout == nil || layout.disabled || !layout.testFieldsOK {
		return bindTestifyTest(t, getTestifyTestFromReflectValue(reflect.ValueOf(t)))
	}
	var found *TestifyTest
	for base := commonBaseForTest(t, layout); base != nil; {
		if bound := getBoundTestifyTest(base); bound != nil {
			found = bound
			break
		}
		parent := pointerWord(base, layout.common.parent)
		if parent == nil {
			break
		}
		// suite.Run registers the parent T; this level is the suite method test.
		if tests, ok := getTestifyTestsByParentT(parent); ok {
			found = findTestifyTest(tests, *fieldPtr[string](base, layout.common.name))
			break
		}
		base = parent
	}
	runtime.KeepAlive(t)
	return bindTestifyTest(t, found)
}

// testifySuitesRegistered lets ordinary tests skip the parent walk.
var testifySuitesRegistered atomic.Bool

// findTestifyTest matches the test name's final "/<method>" element without
// building the suffix string.
func findTestifyTest(tests []TestifyTest, name string) *TestifyTest {
	// Go appends #NN when sibling names collide. Testify methods are Go
	// identifiers and cannot contain #, so this suffix is unambiguous.
	if suffix := strings.LastIndexByte(name, '#'); suffix > strings.LastIndexByte(name, '/') {
		digits := name[suffix+1:]
		valid := len(digits) >= 2
		for _, digit := range digits {
			valid = valid && digit >= '0' && digit <= '9'
		}
		if valid {
			name = name[:suffix]
		}
	}
	for i := range tests {
		method := tests[i].methodName
		if len(name) > len(method) && strings.HasSuffix(name, method) && name[len(name)-len(method)-1] == '/' {
			test := tests[i]
			return &test
		}
	}
	return nil
}

// getTestifyTestFromReflectValue returns the TestifyTest struct for the given reflect.Value (*testing.T or *common for the parent T).
func getTestifyTestFromReflectValue(tValue reflect.Value) *TestifyTest {
	// check if the reflect.Value is valid
	if !tValue.IsValid() || tValue.IsZero() || tValue.IsNil() {
		return nil
	}
	if bound := getBoundTestifyTest(tValue.UnsafePointer()); bound != nil {
		return bound
	}
	// get the parent field for testing.T or common
	member := reflect.Indirect(tValue).FieldByName("parent")
	if !member.IsValid() || member.IsNil() {
		return nil
	}
	memberPtr := unsafe.Pointer(member.UnsafeAddr())

	// let's check if the test parent was registered before (`suite.Run(*testing.T, TestSuite)` auto-instrumentation should register the parent T with the suite instance)
	if tests, ok := getTestifyTestsByParentT(*(*unsafe.Pointer)(memberPtr)); ok {
		// get the name of the test (not the parent)
		var tName string
		if ptr, err := getFieldPointerFromValue(reflect.Indirect(tValue), "name"); err == nil && ptr != nil {
			tName = *(*string)(ptr)
		} else {
			return nil
		}

		// let's find the TestifyTest struct for the current test
		return findTestifyTest(tests, tName)
	} else if member.IsValid() && !member.IsZero() && !member.IsNil() {
		// if the parent T was not registered, let's try to find the TestifyTest struct for the parent T
		// this is required for subtests
		return getTestifyTestFromReflectValue(member)
	}

	return nil
}

// testifyModule returns the module of a suite in the package with the given
// import path. Top-level tests take theirs from symbol names, where the linker
// escapes the package path, so a suite's methods report the same module as
// the tests of their package, aliased alike.
func testifyModule(pkgPath string) string {
	return utils.AliasModule(symbolPackagePath(pkgPath))
}

// symbolPackagePath escapes a package path as the linker does in symbol names
// (cmd/internal/objabi.PathToPrefix): bytes up to a space, '%', '"', bytes
// from 0x7F and the dots of the last element become %xx.
func symbolPackagePath(path string) string {
	slash := strings.LastIndexByte(path, '/')
	var b strings.Builder
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c <= ' ' || c == '%' || c == '"' || c >= 0x7F || (c == '.' && i > slash) {
			fmt.Fprintf(&b, "%%%02x", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// registerTestifySuite registers the Testify suite with the given *testing.T.
func registerTestifySuite(t *testing.T, suite any) {
	// check if the *testing.T and the suite are valid
	if t == nil || suite == nil {
		return
	}

	// get the reflect.Type of the suite
	methodFinder := reflect.TypeOf(suite)
	suiteReflect := methodFinder.Elem()

	// get the suite name and module name
	suiteName := suiteReflect.Name()
	moduleName := testifyModule(suiteReflect.PkgPath())

	// get the parent T pointer
	tPtr := reflect.ValueOf(t).UnsafePointer()

	// get the TestifyTest structs for the parent T in case is not the first Suite registration for the test
	var tests []TestifyTest
	if tmpTests, ok := getTestifyTestsByParentT(tPtr); ok {
		tests = tmpTests
	}

	// check if we already processed the suite
	for _, test := range tests {
		if test.suite == methodFinder {
			// the suite was already registered
			return
		}
	}

	tests = append(tests, testifySuiteMethods(methodFinder, suiteName, moduleName)...)
	setTestifyTestsByParentT(tPtr, tests)
}

func testifySuiteMethods(methodFinder reflect.Type, suiteName, moduleName string) []TestifyTest {
	var tests []TestifyTest
	// iterate over the methods of the suite to find the Test methods
	for i := 0; i < methodFinder.NumMethod(); i++ {
		method := methodFinder.Method(i)

		// get the name for the method
		methodName := method.Name

		// filter out non Test methods
		if !strings.HasPrefix(methodName, "Test") {
			continue
		}

		// get the file for the method
		methodFunc := declaringMethodFunc(methodFinder, methodName)
		if methodFunc == nil {
			methodFunc = runtime.FuncForPC(uintptr(method.Func.UnsafePointer()))
		}
		var methodFile string
		if methodFunc != nil {
			methodFile, _ = methodFunc.FileLine(methodFunc.Entry())
		}

		// append the TestifyTest struct to the tests slice
		tests = append(tests, TestifyTest{
			methodName: methodName,
			suiteName:  fmt.Sprintf("%s/%s", filepath.Base(methodFile), suiteName),
			moduleName: moduleName,
			methodFunc: methodFunc,
			suite:      methodFinder,
		})
	}

	return tests
}

// declaringMethodFunc returns the method that declares name, rather than the
// <autogenerated> wrapper Go gives a suite for a method promoted from an
// embedded struct. Go promotes from the shallowest depth, where the method is
// unique, so the first declaration in breadth-first order is the promoted one.
// A method that an embedded interface declares has no static declaration.
func declaringMethodFunc(suite reflect.Type, name string) *runtime.Func {
	visited := map[reflect.Type]bool{}
	for level := []reflect.Type{suite}; len(level) > 0; {
		var next []reflect.Type
		for _, typ := range level {
			if typ.Kind() == reflect.Pointer {
				typ = typ.Elem()
			}
			if typ.Kind() == reflect.Interface {
				if _, ok := typ.MethodByName(name); ok {
					return nil
				}
				continue
			}
			if visited[typ] {
				continue
			}
			visited[typ] = true
			for _, receiver := range []reflect.Type{typ, reflect.PointerTo(typ)} {
				if fn := declaredMethodFunc(receiver, name); fn != nil {
					return fn
				}
			}
			if typ.Kind() != reflect.Struct {
				continue
			}
			for i := range typ.NumField() {
				if field := typ.Field(i); field.Anonymous {
					next = append(next, field.Type)
				}
			}
		}
		level = next
	}
	return nil
}

func declaredMethodFunc(receiver reflect.Type, name string) *runtime.Func {
	method, ok := receiver.MethodByName(name)
	if !ok {
		return nil
	}
	fn := runtime.FuncForPC(uintptr(method.Func.UnsafePointer()))
	if fn == nil {
		return nil
	}
	if file, _ := fn.FileLine(fn.Entry()); file == "<autogenerated>" {
		return nil
	}
	return fn
}

// registerTestifySuiteScope limits the method lookup to this suite.Run call.
// Nested calls restore the previous suite; a completed scope leaves no stale
// registration on the parent T. The legacy Orchestrion ABI remains above.
func registerTestifySuiteScope(t *testing.T, suite any) func() {
	if t == nil || suite == nil {
		return func() {}
	}
	typ := reflect.TypeOf(suite)
	tests := testifySuiteMethods(typ, typ.Elem().Name(), testifyModule(typ.Elem().PkgPath()))
	ptr := unsafe.Pointer(t)
	testifyTestsByParentTMutex.Lock()
	previous, hadPrevious := testifyTestsByParentT[ptr]
	testifyTestsByParentT[ptr] = tests
	testifySuitesRegistered.Store(true)
	testifyTestsByParentTMutex.Unlock()
	return func() {
		testifyTestsByParentTMutex.Lock()
		if hadPrevious {
			testifyTestsByParentT[ptr] = previous
		} else {
			delete(testifyTestsByParentT, ptr)
		}
		testifyTestsByParentTMutex.Unlock()
	}
}

func getBoundTestifyTest(ptr unsafe.Pointer) *TestifyTest {
	testifyTestsByParentTMutex.RLock()
	defer testifyTestsByParentTMutex.RUnlock()
	return testifyTestsByT[ptr]
}

func bindTestifyTest(t *testing.T, found *TestifyTest) *TestifyTest {
	if found == nil {
		return nil
	}
	ptr := unsafe.Pointer(t)
	testifyTestsByParentTMutex.Lock()
	if existing := testifyTestsByT[ptr]; existing != nil {
		testifyTestsByParentTMutex.Unlock()
		return existing
	}
	testifyTestsByT[ptr] = found
	testifyTestsByParentTMutex.Unlock()
	t.Cleanup(func() {
		testifyTestsByParentTMutex.Lock()
		delete(testifyTestsByT, ptr)
		testifyTestsByParentTMutex.Unlock()
	})
	return found
}

func getTestifyTestsByParentT(ptr unsafe.Pointer) ([]TestifyTest, bool) {
	testifyTestsByParentTMutex.RLock()
	defer testifyTestsByParentTMutex.RUnlock()
	if tests, ok := testifyTestsByParentT[ptr]; ok {
		return tests, true
	}
	return nil, false
}

func setTestifyTestsByParentT(ptr unsafe.Pointer, tests []TestifyTest) {
	testifyTestsByParentTMutex.Lock()
	defer testifyTestsByParentTMutex.Unlock()
	testifyTestsByParentT[ptr] = tests
	testifySuitesRegistered.Store(true)
}
