package integration

import (
	"os"
	"path/filepath"
	"testing"
)

// rules_test_optimization names a test binary's label-derived package after
// the package under test with DD_TEST_OPTIMIZATION_GO_MODULE_ALIAS. The
// fixture's external test package keeps its suffix under the alias.
func TestMiniGoModuleAlias(t *testing.T) {
	dir, driver := prepareMiniFixture(t)
	bin := compileMini(t, dir, driver)
	cache := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cache, "cache", "http"), 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"manifest.txt":             "1\n",
		"cache/http/settings.json": `{"data":{"attributes":{"known_tests_enabled":false,"flaky_test_retries_enabled":false,"test_management":{"enabled":false}}}}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(cache, filepath.FromSlash(name)), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, alias, want string
	}{
		{"aliased", "example.com/dd-ci-testing-fixture=example.com/aliased", "example.com/aliased_test"},
		{"other package", "example.com/other=example.com/aliased", "example.com/dd-ci-testing-fixture_test"},
		{"unset", "", "example.com/dd-ci-testing-fixture_test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := t.TempDir()
			env := testEnv("DD_CIVISIBILITY_ENABLED=true", "DD_TEST_OPTIMIZATION_PAYLOADS_IN_FILES=true",
				"DD_TEST_OPTIMIZATION_MANIFEST_FILE="+filepath.Join(cache, "manifest.txt"),
				"TEST_UNDECLARED_OUTPUTS_DIR="+output, "DD_TEST_OPTIMIZATION_GO_MODULE_ALIAS="+tc.alias)
			stdout, stderr, code := command(t, dir, env, bin, "-test.run=^TestPass$")
			if code != 0 {
				t.Fatalf("exit %d:\n%s\n%s", code, stdout, stderr)
			}
			modules := map[string]map[any]bool{}
			for _, event := range readBazelEvents(t, output).events {
				meta, _ := event["content"].(map[string]any)["meta"].(map[string]any)
				switch event["type"] {
				case "test", "test_suite_end", "test_module_end":
					if modules[event["type"].(string)] == nil {
						modules[event["type"].(string)] = map[any]bool{}
					}
					modules[event["type"].(string)][meta["test.module"]] = true
				}
			}
			for _, kind := range []string{"test", "test_suite_end", "test_module_end"} {
				if len(modules[kind]) != 1 || !modules[kind][tc.want] {
					t.Fatalf("%s events report modules %v, want only %q", kind, modules[kind], tc.want)
				}
			}
		})
	}
}
