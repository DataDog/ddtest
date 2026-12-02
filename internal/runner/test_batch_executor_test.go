package runner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/DataDog/ddtest/internal/errcode"
	"github.com/stretchr/testify/require"
)

func TestLoadTestBatch_EmptyFile(t *testing.T) {
	tempDir := t.TempDir()
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(tempDir)

	_ = os.WriteFile("empty.txt", []byte(""), 0644)

	files, err := loadTestBatch("empty.txt")
	if err != nil {
		t.Fatalf("loadTestBatch() should not return error for empty file, got: %v", err)
	}

	if len(files) != 0 {
		t.Errorf("Expected 0 files for empty file, got %d", len(files))
	}
}

func TestLoadTestBatch_WithContent(t *testing.T) {
	tempDir := t.TempDir()
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(tempDir)

	content := "test/file1_test.rb\n  test/file2_test.rb  \n\ntest/file3_test.rb\n"
	_ = os.WriteFile("tests.txt", []byte(content), 0644)

	files, err := loadTestBatch("tests.txt")
	if err != nil {
		t.Fatalf("loadTestBatch() should not return error, got: %v", err)
	}

	expected := []string{"test/file1_test.rb", "test/file2_test.rb", "test/file3_test.rb"}
	if !slices.Equal(files, expected) {
		t.Errorf("Expected files %v, got %v", expected, files)
	}
}

func TestRunBatch(t *testing.T) {
	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		RunTestsCalls: []RunTestsCall{},
	}

	testFiles := []string{"test/file1_test.rb", "test/file2_test.rb"}
	workerEnvMap := map[string]string{
		"NODE_INDEX":       "{{nodeIndex}}",
		"WORKER_INDEX":     "{{workerIndex}}",
		"WORKER_RESOURCES": "node_{{nodeIndex}}_worker_{{workerIndex}}",
		"STATIC":           "value",
	}

	err := newTestExecutor(context.Background(), mockFramework, workerEnvMap, roundRobinTestPlanner{}).runBatch(testFiles, 5, 3)
	if err != nil {
		t.Fatalf("runBatch() should not return error, got: %v", err)
	}

	if mockFramework.GetRunTestsCallsCount() != 1 {
		t.Fatalf("Expected 1 call, got %d", mockFramework.GetRunTestsCallsCount())
	}

	call := mockFramework.GetRunTestsCalls()[0]

	if !slices.Equal(call.TestFiles, testFiles) {
		t.Errorf("Expected test files %v, got %v", testFiles, call.TestFiles)
	}

	if call.EnvMap["NODE_INDEX"] != "5" {
		t.Errorf("Expected NODE_INDEX=5, got %s", call.EnvMap["NODE_INDEX"])
	}

	if call.EnvMap["WORKER_INDEX"] != "3" {
		t.Errorf("Expected WORKER_INDEX=3, got %s", call.EnvMap["WORKER_INDEX"])
	}

	if call.EnvMap["WORKER_RESOURCES"] != "node_5_worker_3" {
		t.Errorf("Expected WORKER_RESOURCES=node_5_worker_3, got %s", call.EnvMap["WORKER_RESOURCES"])
	}

	if call.EnvMap["STATIC"] != "value" {
		t.Errorf("Expected STATIC=value, got %s", call.EnvMap["STATIC"])
	}
}

func TestRunBatchChecksPrerequisitesBeforeExecution(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(fmt.Sprint(fails), func(t *testing.T) {
			failure := errors.New("selected bundle has no tracer")
			checked := false
			fw := &MockFramework{}
			fw.ExecutionPlatform = &MockPlatform{SanityCheckFunc: func(ctx context.Context, env map[string]string) error {
				require.Equal(t, "gemfiles/worker_2_3.gemfile", env["BUNDLE_GEMFILE"])
				require.Equal(t, "vendor/worker_3", env["BUNDLE_PATH"])
				require.Equal(t, "-rproject_loader", env["RUBYOPT"])
				require.Equal(t, t.Context(), ctx)
				require.Zero(t, fw.GetRunTestsCallsCount())
				checked = true
				if fails {
					return failure
				}
				return nil
			}}
			input := map[string]string{"BUNDLE_GEMFILE": "gemfiles/worker_{{nodeIndex}}_{{workerIndex}}.gemfile", "BUNDLE_PATH": "vendor/worker_{{workerIndex}}", "RUBYOPT": "-rproject_loader"}
			original := maps.Clone(input)
			err := newTestExecutor(t.Context(), fw, input, roundRobinTestPlanner{}).runBatch([]string{"test.rb"}, 2, 3)
			require.True(t, checked)
			require.Equal(t, original, input)
			if fails {
				require.ErrorIs(t, err, failure)
				require.Equal(t, errcode.RunPlatformDetectionFailed, errcode.CodeOf(err))
				require.Zero(t, fw.GetRunTestsCallsCount())
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, fw.GetRunTestsCallsCount())
				require.Equal(t, "gemfiles/worker_2_3.gemfile", fw.GetRunTestsCalls()[0].EnvMap["BUNDLE_GEMFILE"])
			}
		})
	}
}
