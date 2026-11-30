// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

package utils

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/bazel"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/constants"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/env"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/log"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/osinfo"
)

var (
	// ciTags holds the CI/CD environment variable information.
	currentCiTags        map[string]string // currentCiTags holds the CI/CD tags after originalCiTags + addedTags
	originalCiTags       map[string]string // originalCiTags holds the original CI/CD tags after all the CMDs
	addedTags            map[string]string // addedTags holds the tags added by the user
	runtimeTagsOverrides map[string]string // runtimeTagsOverrides holds the OS and runtime tags set in DD_TEST_OPTIMIZATION_RUNTIME_TAGS
	ciTagsMutex          sync.Mutex
	ciTagsRevision       uint64 // Advances when a new immutable tag snapshot is published.
	ciTagsSnapshot       map[string]string
	ciTagsDirty          bool // The current map was rebuilt after an explicit update.
	ciTagsEscaped        bool // GetCITags exposed this map to legacy direct edits.

	// ciMetrics holds the CI/CD environment numeric variable information
	currentCiMetrics  map[string]float64 // currentCiMetrics holds the CI/CD metrics after originalCiMetrics + addedMetrics
	originalCiMetrics map[string]float64 // originalCiMetrics holds the original CI/CD metrics after all the CMDs
	addedMetrics      map[string]float64 // addedMetrics holds the metrics added by the user
	ciMetricsMutex    sync.Mutex

	// Preserve provider evidence before explicit overrides change reported tags.
	originalProviderTags map[string]string

	getProviderTagsFunc = getCIProviderTags
	getLocalGitDataFunc = getLocalGitData
	fetchCommitDataFunc = fetchCommitData
	// applyEnvironmentalDataIfRequiredFunc is a must-not-call test seam used to prove payload-file mode skips git enrichment.
	applyEnvironmentalDataIfRequiredFunc = applyEnvironmentalDataIfRequired
)

// GetCITags retrieves and caches the CI/CD tags from environment variables.
// It initializes the ciTags map if it is not already initialized.
// This function is thread-safe due to the use of a mutex.
//
// Returns:
//
//	A map[string]string containing the CI/CD tags.
func GetCITags() map[string]string {
	ciTagsMutex.Lock()
	defer ciTagsMutex.Unlock()
	tags := getCITagsLocked()
	ciTagsEscaped = true
	return tags
}

// GetCITagsReadOnly returns an immutable snapshot for internal readers. Callers
// must use AddCITags/AddCITagsMap for updates, or GetCITags for legacy direct edits.
func GetCITagsReadOnly() map[string]string {
	tags, _ := GetCITagsSnapshot()
	return tags
}

// GetCITagsSnapshot returns read-only tags and their revision together. Updates
// publish a new map; callers retaining an older snapshot keep its original values.
// The revision lets Mini prepare shared metadata once per published snapshot.
func GetCITagsSnapshot() (map[string]string, uint64) {
	ciTagsMutex.Lock()
	defer ciTagsMutex.Unlock()
	tags := getCITagsLocked()
	// GetCITags historically exposes the cached map. Retain sequential direct
	// edits as well as AddCITags updates; the published snapshot owns its copy.
	if ciTagsSnapshot == nil || (ciTagsDirty || ciTagsEscaped) && !maps.Equal(tags, ciTagsSnapshot) {
		ciTagsSnapshot = maps.Clone(tags)
		ciTagsRevision++
	}
	ciTagsDirty = false
	return ciTagsSnapshot, ciTagsRevision
}

func getCITagsLocked() map[string]string {

	// Return the current tags if they are already initialized
	if currentCiTags != nil {
		return currentCiTags
	}

	if originalCiTags == nil {
		// If the original tags are not initialized, create them
		originalCiTags = createCITagsMap()
	}

	// Create a new map with the added tags
	newTags := maps.Clone(originalCiTags)
	maps.Copy(newTags, addedTags)

	// Update the current tags
	currentCiTags = newTags
	ciTagsDirty, ciTagsEscaped = true, false
	return currentCiTags
}

// AddCITags adds a new tag to the CI/CD tags map.
func AddCITags(tagName, tagValue string) {
	ciTagsMutex.Lock()
	defer ciTagsMutex.Unlock()

	// Add the tag to the added tags dictionary
	if addedTags == nil {
		addedTags = make(map[string]string)
	}
	addedTags[tagName] = tagValue

	// Reset the current tags
	currentCiTags = nil
}

// AddCITagsMap adds a new map of tags to the CI/CD tags map.
func AddCITagsMap(tags map[string]string) {
	if tags == nil {
		return
	}

	ciTagsMutex.Lock()
	defer ciTagsMutex.Unlock()

	// Add the tag to the added tags dictionary
	if addedTags == nil {
		addedTags = make(map[string]string)
	}
	maps.Copy(addedTags, tags)

	// Reset the current tags
	currentCiTags = nil
}

// ResetCITags resets the CI/CD tags to their original values.
// Callers must finish the previous checkout's Git operations before resetting.
func ResetCITags() {
	resetCheckout()
	ciTagsMutex.Lock()
	defer ciTagsMutex.Unlock()

	originalCiTags = nil
	originalProviderTags = nil
	currentCiTags = nil
	addedTags = nil
	runtimeTagsOverrides = nil
}

// GetCIMetrics retrieves and caches the CI/CD metrics from environment variables.
// It initializes the ciMetrics map if it is not already initialized.
// This function is thread-safe due to the use of a mutex.
//
// Returns:
//
//	A map[string]float64 containing the CI/CD metrics.
func GetCIMetrics() map[string]float64 {
	ciMetricsMutex.Lock()
	defer ciMetricsMutex.Unlock()

	// Return the current metrics if they are already initialized
	if currentCiMetrics != nil {
		return currentCiMetrics
	}

	if originalCiMetrics == nil {
		// If the original metrics are not initialized, create them
		originalCiMetrics = createCIMetricsMap()
	}

	// Create a new map with the added metrics
	newMetrics := maps.Clone(originalCiMetrics)
	maps.Copy(newMetrics, addedMetrics)

	// Update the current metrics
	currentCiMetrics = newMetrics
	return currentCiMetrics
}

// AddCIMetrics adds a new metric to the CI/CD metrics map.
func AddCIMetrics(metricName string, metricValue float64) {
	ciMetricsMutex.Lock()
	defer ciMetricsMutex.Unlock()

	// Add the metric to the added metrics dictionary
	if addedMetrics == nil {
		addedMetrics = make(map[string]float64)
	}
	addedMetrics[metricName] = metricValue

	// Reset the current metrics
	currentCiMetrics = nil
}

// AddCIMetricsMap adds a new map of metrics to the CI/CD metrics map.
func AddCIMetricsMap(metrics map[string]float64) {
	if metrics == nil {
		return
	}

	ciMetricsMutex.Lock()
	defer ciMetricsMutex.Unlock()

	// Add the metric to the added metrics dictionary
	if addedMetrics == nil {
		addedMetrics = make(map[string]float64)
	}
	maps.Copy(addedMetrics, metrics)

	// Reset the current metrics
	currentCiMetrics = nil
}

// ResetCIMetrics resets the CI/CD metrics to their original values.
func ResetCIMetrics() {
	ciMetricsMutex.Lock()
	defer ciMetricsMutex.Unlock()

	originalCiMetrics = nil
	currentCiMetrics = nil
	addedMetrics = nil
}

// GetRelativePathFromCITagsSourceRoot calculates the relative path from the selected checkout root to the specified path.
// If no checkout root or CI workspace is available in the tags, it returns the original path.
//
// Parameters:
//
//	path - The absolute or relative file path for which the relative path should be calculated.
//
// Returns:
//
//	The relative path from the CI workspace root to the specified path, or the original path if an error occurs.
func GetRelativePathFromCITagsSourceRoot(path string) string {
	if root := GetCITagsSourceRoot(); root != "" {
		if relative, err := filepath.Rel(root, path); err == nil {
			return filepath.ToSlash(relative)
		}
	}
	return path
}

// GetRuntimeTagsOverrides returns the OS and runtime tag values set in DD_TEST_OPTIMIZATION_RUNTIME_TAGS, keyed by tag name.
func GetRuntimeTagsOverrides() map[string]string {
	GetCITags()
	ciTagsMutex.Lock()
	defer ciTagsMutex.Unlock()
	return runtimeTagsOverrides
}

// parseRuntimeTagsOverrides reads DD_TEST_OPTIMIZATION_RUNTIME_TAGS. Unsupported keys, non-string values and blank
// values are ignored.
func parseRuntimeTagsOverrides() map[string]string {
	value := strings.TrimSpace(env.Get(constants.CIVisibilityRuntimeTagsEnvironmentVariable))
	if value == "" {
		return nil
	}

	var overrides map[string]json.RawMessage
	if err := json.Unmarshal([]byte(value), &overrides); err != nil || overrides == nil {
		log.Warn("civisibility: ignoring %s=%q, expected a JSON object", constants.CIVisibilityRuntimeTagsEnvironmentVariable, value) //errtrack:ignore invalid user configuration
		return nil
	}

	tags := map[string]string{}
	for _, tag := range []string{constants.OSPlatform, constants.OSVersion, constants.OSArchitecture, constants.RuntimeName, constants.RuntimeVersion} {
		var override string
		if json.Unmarshal(overrides[tag], &override) == nil {
			if override = strings.TrimSpace(override); override != "" {
				tags[tag] = override
			}
		}
	}
	return tags
}

// createCITagsMap creates a map of CI/CD tags by extracting information from environment variables and the local Git repository.
// It also adds OS and runtime information to the tags.
//
// Returns:
//
//	A map[string]string containing the extracted CI/CD tags.
func createCITagsMap() map[string]string {
	localTags := getProviderTagsFunc()
	providerTags := maps.Clone(localTags)
	originalProviderTags = providerTags
	normalizeCommitSHAs(originalProviderTags)

	// Populate runtime values
	localTags[constants.OSPlatform] = runtime.GOOS
	localTags[constants.OSVersion] = osinfo.OSVersion()
	localTags[constants.OSArchitecture] = runtime.GOARCH
	localTags[constants.RuntimeName] = runtime.Compiler
	localTags[constants.RuntimeVersion] = runtime.Version()
	runtimeTagsOverrides = parseRuntimeTagsOverrides()
	maps.Copy(localTags, runtimeTagsOverrides)
	log.Debug("civisibility: os platform: %s", localTags[constants.OSPlatform])
	log.Debug("civisibility: os architecture: %s", localTags[constants.OSArchitecture])
	log.Debug("civisibility: runtime version: %s", localTags[constants.RuntimeVersion])

	// Get command line test command. A process in ddto's test session
	// reports ddto's: the session's events and fingerprints match its own.
	cmd := testCommand(os.Args)
	session, _ := HandedCLISession()
	if session != nil {
		cmd = session.Command
	}
	localTags[constants.TestCommand] = cmd
	// The command, and a session name made from it, hold the test's arguments,
	// which can carry a token: debug lines say only where they come from.
	log.Debug("civisibility: test command from the CLI's session: %t", session != nil)

	// Populate the test session name
	sessionNameSource := "the test command"
	if testSessionName, ok := env.Lookup(constants.CIVisibilityTestSessionNameEnvironmentVariable); ok {
		localTags[constants.TestSessionName] = testSessionName
		sessionNameSource = constants.CIVisibilityTestSessionNameEnvironmentVariable
	} else if jobName, ok := localTags[constants.CIJobName]; ok {
		localTags[constants.TestSessionName] = fmt.Sprintf("%s-%s", jobName, cmd)
		sessionNameSource = "the CI job name and the test command"
	} else {
		localTags[constants.TestSessionName] = cmd
	}
	log.Debug("civisibility: test session name from %s", sessionNameSource)

	// Check if the user provided the test service
	if ddService := env.Get("DD_SERVICE"); ddService != "" {
		localTags[constants.UserProvidedTestServiceTag] = "true"
	} else {
		localTags[constants.UserProvidedTestServiceTag] = "false"
	}

	if bazel.IsPayloadFilesModeEnabled() {
		// Payload-file mode relies on the environmental data file instead of invoking the Git CLI.
		applyEnvironmentalDataIfRequiredFunc(localTags)
		applyCheckoutMetadata(localTags, localGitData{}, providerTags)
		log.Debug("civisibility: skipping local git enrichment in payload-file mode")
	} else {
		// Populate missing git data. ddto's CLI may have read it once for every
		// test process of this checkout.
		_, cliRecord := HandedCLIGitState()
		var gitData localGitData
		if cliRecord != nil {
			gitData = cliRecord.localGitData()
		} else {
			gitData, _ = getLocalGitDataFunc()
		}

		applyEnvironmentalDataIfRequiredFunc(localTags)
		applyCheckoutMetadata(localTags, gitData, providerTags)
		// Preserve the existing unknown-field tags when local Git is unreadable.
		for _, key := range []string{constants.CIWorkspacePath, constants.GitRepositoryURL, constants.GitCommitSHA, constants.GitBranch} {
			if _, ok := localTags[key]; !ok {
				localTags[key] = ""
			}
		}

		// If the head commit SHA is available, populate additional Git head metadata
		if headCommitSha := checkoutOperationTags(localTags, providerTags)[constants.GitHeadCommit]; headCommitSha != "" {
			headCommitData, handed, err := localCommitData{}, false, error(nil)
			if cliRecord != nil {
				headCommitData, handed, err = cliRecord.headCommitData(headCommitSha)
			}
			// ddto's Git worker fetches a missing head commit only once a
			// test process uses its state (FetchCLIHeadCommit): it, and the
			// session that ddto sends after go test, read it without fetching.
			switch {
			case handed:
			case cliGitStateOwned:
				headCommitData, err = localCommitDataFunc(headCommitSha)
			default:
				headCommitData, err = fetchCommitDataFunc(headCommitSha)
			}
			if errors.Is(err, errCommitNotFetched) {
				log.Debug("civisibility: head commit %s not fetched yet", headCommitSha)
			} else if err != nil {
				log.Warn("civisibility: failed to fetch head commit data for %s: %s", headCommitSha, err.Error())
			} else if headCommitSha == headCommitData.CommitSha {
				localTags[constants.GitHeadAuthorDate] = headCommitData.AuthorDate.String()
				localTags[constants.GitHeadAuthorName] = headCommitData.AuthorName
				localTags[constants.GitHeadAuthorEmail] = headCommitData.AuthorEmail
				localTags[constants.GitHeadCommitterDate] = headCommitData.CommitterDate.String()
				localTags[constants.GitHeadCommitterName] = headCommitData.CommitterName
				localTags[constants.GitHeadCommitterEmail] = headCommitData.CommitterEmail
				localTags[constants.GitHeadMessage] = headCommitData.CommitMessage
			} else {
				log.Warn("civisibility: head commit SHA %s does not match the fetched commit SHA %s", headCommitSha, headCommitData.CommitSha)
			}
		}

	}

	// Apply the Bazel provider fallback only after all other CI provider sources had a chance to populate the tag.
	mode := bazel.CurrentMode()
	if (mode.ManifestEnabled || mode.PayloadFilesEnabled) && localTags[constants.CIProviderName] == "" {
		localTags[constants.CIProviderName] = "bazel"
	}

	log.Debug("civisibility: workspace directory: %s", localTags[constants.CIWorkspacePath])
	log.Debug("civisibility: common tags created with %d items", len(localTags))
	return localTags
}

// volatileTestFlags name the go test flags whose values change between runs of
// the same command: -test.v's output mode and the paths that go test injects,
// the coverage directory and profile in its work directory, the result
// cache's log file, the absolute output directory and the fuzz cache.
var volatileTestFlags = []string{"test.gocoverdir=", "test.v=", "test.testlogfile=", "test.coverprofile=", "test.outputdir=", "test.fuzzcachedir="}

// testCommand joins the binary name and its arguments without the volatile
// flags, to make the command more stable. Upstream joins the arguments first
// and removes `(?si)-test.v=(.*)\s`-style matches; their greedy `.*` also
// removed every later argument, and go test passes -test.testlogfile first
// for a cacheable run, so the command was often only the binary name.
// TestCommand returns the test.command of a process started with args: the
// program's base name and the arguments that do not change from run to run.
func TestCommand(args []string) string { return testCommand(args) }

func testCommand(args []string) string {
	if len(args) == 0 {
		return ""
	}
	kept := []string{filepath.Base(args[0])}
	for _, arg := range args[1:] {
		if !isVolatileTestFlag(arg) {
			kept = append(kept, arg)
		}
	}
	return strings.TrimSpace(strings.Join(kept, " "))
}

// isVolatileTestFlag reports whether arg sets one of volatileTestFlags, in the
// flag package's -name=value or --name=value form. Like upstream's (?i)
// patterns, the name is matched without regard to case.
func isVolatileTestFlag(arg string) bool {
	name, found := strings.CutPrefix(arg, "-")
	if !found {
		return false
	}
	name = strings.TrimPrefix(name, "-")
	for _, prefix := range volatileTestFlags {
		if len(name) >= len(prefix) && strings.EqualFold(name[:len(prefix)], prefix) {
			return true
		}
	}
	return false
}

// createCIMetricsMap creates a map of CI/CD tags by extracting information from environment variables and runtime information.
//
// Returns:
//
//	A map[string]float64 containing the metrics extracted
func createCIMetricsMap() map[string]float64 {
	localMetrics := make(map[string]float64)
	localMetrics[constants.LogicalCPUCores] = float64(runtime.NumCPU())

	log.Debug("civisibility: common metrics created with %d items", len(localMetrics))
	return localMetrics
}
