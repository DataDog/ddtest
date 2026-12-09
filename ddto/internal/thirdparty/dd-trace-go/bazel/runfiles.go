package bazel

import (
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/env"
	logger "github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/log"
)

// A Bazel test's TestMain or helpers may change its environment and
// directory before the session reads them, so they are captured as the
// package initializes.
var (
	testTarget                     = strings.TrimSpace(env.Get("TEST_TARGET"))
	testShard, testShards, sharded = parseTestShard(env.Get("TEST_SHARD_INDEX"), env.Get("TEST_TOTAL_SHARDS"))
	startDirectory                 = workspaceRelative()
)

// TestTarget returns the label of the Bazel test that runs this process, or "" outside one.
func TestTarget() string { return testTarget }

// TestShard returns the 1-based shard that this process runs and the shard count, for a sharded Bazel test.
func TestShard() (index, total int, ok bool) { return testShard, testShards, sharded }

// parseTestShard reads Bazel's 0-based TEST_SHARD_INDEX and TEST_TOTAL_SHARDS;
// one shard, or values out of range, mean the test is not sharded.
func parseTestShard(index, total string) (int, int, bool) {
	shards, err := strconv.Atoi(strings.TrimSpace(total))
	if err != nil || shards < 2 {
		return 0, 0, false
	}
	shard, err := strconv.Atoi(strings.TrimSpace(index))
	if err != nil || shard < 0 || shard >= shards {
		return 0, 0, false
	}
	return shard + 1, shards, true
}

// WorkingDirectory returns the directory the Bazel test started in, relative to the main repository in its
// runfiles. The runfiles mirror the workspace, so a test reports the same directory on every machine and in
// every sandbox.
func WorkingDirectory() (string, bool) { return startDirectory, startDirectory != "" }

func workspaceRelative() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	return runfilesRelative(env.Get("TEST_WORKSPACE"), dir, env.Get("RUNFILES_DIR"), env.Get("TEST_SRCDIR"))
}

// runfilesRelative returns dir relative to the workspace's tree under the
// first runfiles root that contains it, or "" when none does.
func runfilesRelative(workspace, dir string, roots ...string) string {
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return ""
	}
	for _, root := range roots {
		if root = strings.TrimSpace(root); root != "" {
			relative, err := filepath.Rel(filepath.Join(root, workspace), dir)
			if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				return filepath.ToSlash(relative)
			}
		}
	}
	return ""
}

// SourceRlocation finds, in a Bazel test's runfiles, a source file that the
// compiler recorded relative to the execution root, as rules_go's -trimpath
// does: "external/<repository>/<path>" names a file of that repository, and
// any other relative path a file of the main repository, TEST_WORKSPACE. The
// test runs in its package's directory, so the relative path does not open
// from there. The file is found only when the build stages it as a runfile.
func SourceRlocation(logical string) (string, bool) {
	workspace := strings.TrimSpace(env.Get("TEST_WORKSPACE"))
	if workspace == "" || logical == "" || filepath.IsAbs(logical) {
		return "", false
	}
	logical = path.Clean(filepath.ToSlash(logical))
	if logical == "." || logical == ".." || strings.HasPrefix(logical, "../") {
		return "", false
	}
	rlocation := path.Join(workspace, logical)
	if external, ok := strings.CutPrefix(logical, "external/"); ok {
		rlocation = external
	}
	for _, root := range []string{"RUNFILES_DIR", "TEST_SRCDIR"} {
		if dir := strings.TrimSpace(env.Get(root)); dir != "" {
			if found, ok := existingFilePath(filepath.Join(dir, filepath.FromSlash(rlocation))); ok {
				logger.Debug("civisibility: resolved source %s via %s to %s", logical, root, absolutePathForLog(found))
				return found, true
			}
		}
	}
	if manifest := strings.TrimSpace(env.Get("RUNFILES_MANIFEST_FILE")); manifest != "" {
		if candidate, ok := resolveRunfilesManifestEntry(manifest, rlocation); ok {
			if found, ok := existingFilePath(candidate); ok {
				return found, true
			}
		}
	}
	logger.Debug("civisibility: source %s is not a runfile of the test (rlocation %s)", logical, rlocation)
	return "", false
}
