package testoptimization

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/git"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/DataDog/ddtest/internal/testoptimization/api"
	"github.com/DataDog/ddtest/internal/utils"
)

const autoDetectServiceName = ""

type testOptimizationCloseAction func()

type BackendRequestTimings = api.BackendRequestTimings

type searchCommitsResponse struct {
	LocalCommits  []string
	RemoteCommits []string
	IsOk          bool
}

type TestOptimizationClient struct {
	apiTransport              api.Transport
	newAPITransport           func(serviceName string, testSkippingLevel settings.TestSkippingLevel) api.Transport
	cacheManager              *CacheManager
	gitCommands               *git.CommandRunner
	repositoryChangesUploader func() (int64, error)

	initializationOnce   sync.Once
	settingsOnce         sync.Once
	testOptimizationOnce sync.Once
	closeActionsMutex    sync.Mutex
	closeActions         []testOptimizationCloseAction
	settings             *api.SettingsResponseData
	knownTests           *api.KnownTestsResponseData
	skippables           api.Skippables
	testManagementTests  *api.TestManagementTestsResponseDataModules
	testSuiteDurations   *api.TestSuiteDurationsResponseData
	testSkippingLevel    settings.TestSkippingLevel
	// unanswered are the failed requests whose answers decide what may skip; see UnansweredError.
	unanswered error
}

func NewTestOptimizationClient() *TestOptimizationClient {
	return NewTestOptimizationClientWithTestSkippingLevel(settings.TestSkippingLevelTest)
}

func NewTestOptimizationClientWithTestSkippingLevel(testSkippingLevel settings.TestSkippingLevel) *TestOptimizationClient {
	return NewTestOptimizationClientWithTelemetry(testSkippingLevel, telemetry.NoopClient())
}

// NewTestOptimizationClientWithTelemetry creates a Test Optimization client
// whose backend transport reports internal metrics through telemetryClient.
func NewTestOptimizationClientWithTelemetry(testSkippingLevel settings.TestSkippingLevel, telemetryClient telemetry.Client) *TestOptimizationClient {
	if telemetryClient == nil {
		telemetryClient = telemetry.NoopClient()
	}
	newAPITransport := func(serviceName string, level settings.TestSkippingLevel) api.Transport {
		return api.NewTransportWithTelemetry(serviceName, level, telemetryClient)
	}
	client := newTestOptimizationClientWithTestSkippingLevel(nil, newAPITransport, nil, testSkippingLevel)
	client.gitCommands = git.NewCommandRunner(telemetry.NewGitCommandTelemetry(telemetryClient))
	return client
}

// NewSelectionClient asks for skippables at testSkippingLevel, owns a worker configuration and does not write
// response caches. Without a checkout of the commit the tags name it uploads no git metadata, since the process's
// working directory is not that repository.
func NewSelectionClient(testSkippingLevel settings.TestSkippingLevel, tags map[string]string, checkout bool, telemetryClient telemetry.Client) *TestOptimizationClient {
	if telemetryClient == nil {
		telemetryClient = telemetry.NoopClient()
	}
	client := NewTestOptimizationClientWithTelemetry(testSkippingLevel, telemetryClient)
	client.cacheManager.disabled = true
	client.newAPITransport = func(serviceName string, level settings.TestSkippingLevel) api.Transport {
		return api.NewTransportWithConfigurations(serviceName, level, tags, telemetryClient)
	}
	if !checkout {
		client.repositoryChangesUploader = func() (int64, error) {
			slog.Debug("testoptimization: no checkout; skipping the repository changes upload")
			return 0, nil
		}
	}
	return client
}

// Connect resolves the Datadog connection from the environment and keeps it, so later requests no longer read
// the environment's credentials. It reports whether a connection was resolved.
func (c *TestOptimizationClient) Connect() bool {
	return c.ensureAPITransport(autoDetectServiceName) != nil
}

// UploadRepositoryChanges uploads the git metadata of the checkout's selected commit that Datadog does not have yet,
// so a process without the checkout can ask about the commit.
func (c *TestOptimizationClient) UploadRepositoryChanges() (int64, error) {
	if !c.Connect() {
		return 0, fmt.Errorf("testoptimization: no Datadog connection")
	}
	return c.uploadRepositoryChanges()
}

func NewTestOptimizationClientWithDependencies(apiTransport api.Transport) *TestOptimizationClient {
	return newTestOptimizationClient(apiTransport, nil, func() (int64, error) { return 0, nil })
}

func newTestOptimizationClient(
	apiTransport api.Transport,
	newAPITransport func(serviceName string, testSkippingLevel settings.TestSkippingLevel) api.Transport,
	repositoryChangesUploader func() (int64, error),
) *TestOptimizationClient {
	return newTestOptimizationClientWithTestSkippingLevel(
		apiTransport,
		newAPITransport,
		repositoryChangesUploader,
		settings.TestSkippingLevelTest,
	)
}

func newTestOptimizationClientWithTestSkippingLevel(
	apiTransport api.Transport,
	newAPITransport func(serviceName string, testSkippingLevel settings.TestSkippingLevel) api.Transport,
	repositoryChangesUploader func() (int64, error),
	testSkippingLevel settings.TestSkippingLevel,
) *TestOptimizationClient {
	if apiTransport == nil && newAPITransport == nil {
		newAPITransport = api.NewTransportWithServiceNameAndTestSkippingLevel
	}

	return &TestOptimizationClient{
		apiTransport:              apiTransport,
		newAPITransport:           newAPITransport,
		cacheManager:              NewCacheManager(),
		gitCommands:               git.NewCommandRunner(nil),
		repositoryChangesUploader: repositoryChangesUploader,
		testSkippingLevel:         testSkippingLevel,
	}
}

func (c *TestOptimizationClient) Initialize(tags map[string]string) error {
	environment.AddCITagsMap(tags)

	startTime := time.Now()
	c.ensureTestOptimizationSessionInitialized()

	// Fetch and store settings.
	c.settings = c.GetSettings()

	duration := time.Since(startTime)
	slog.Debug("Finished Datadog Test Optimization initialization", "duration", duration)

	return nil
}

func (c *TestOptimizationClient) GetSettings() *api.SettingsResponseData {
	return c.ensureSettingsInitialization(autoDetectServiceName)
}

// UnansweredError reports the requests whose answers decide what may skip that Datadog didn't answer: the settings,
// the skippable tests and the test management tests, among those made so far. It is nil when each was answered or
// not needed. Without these answers nothing is skippable, as when Datadog says so, and a caller that reports why a
// command runs can tell the two apart with it.
func (c *TestOptimizationClient) UnansweredError() error {
	return c.unanswered
}

func (c *TestOptimizationClient) GetSkippables() api.Skippables {
	c.ensureTestOptimizationInitialized()
	if c.skippables.Tests == nil {
		c.skippables.Tests = api.SkippableTests{}
	}
	if c.skippables.Suites == nil {
		c.skippables.Suites = api.SkippableSuites{}
	}

	if c.apiTransport != nil {
		if err := c.cacheManager.StoreSkippableTestsCache(c.apiTransport.GetSkippableTestsRawResponse()); err != nil {
			slog.Warn("Failed to store skippable tests cache", "error", err)
		}
	}

	return c.skippables
}

func (c *TestOptimizationClient) GetKnownTests() *api.KnownTestsResponseData {
	if c.settings == nil || !c.settings.KnownTestsEnabled {
		return nil
	}
	c.ensureTestOptimizationInitialized()
	return c.knownTests
}

func (c *TestOptimizationClient) GetTestManagementTestsData() *api.TestManagementTestsResponseDataModules {
	if c.settings == nil || !c.settings.TestManagement.Enabled {
		return nil
	}
	c.ensureTestOptimizationInitialized()
	return c.testManagementTests
}

func (c *TestOptimizationClient) GetDisabledTests() map[string]bool {
	return disabledTestsFromTestManagementData(c.GetTestManagementTestsData())
}

func (c *TestOptimizationClient) GetTestSuiteDurations() *api.TestSuiteDurationsResponseData {
	if c.testSuiteDurations != nil {
		return c.testSuiteDurations
	}

	testOptimizationTransport := c.ensureAPITransport(autoDetectServiceName)
	if testOptimizationTransport == nil {
		c.testSuiteDurations = &api.TestSuiteDurationsResponseData{
			TestSuites: map[string]map[string]api.TestSuiteDurationInfo{},
		}
		return c.testSuiteDurations
	}
	c.testSuiteDurations = testOptimizationTransport.GetTestSuiteDurations()
	return c.testSuiteDurations
}

func (c *TestOptimizationClient) BackendRequestTimings() BackendRequestTimings {
	if c.apiTransport == nil {
		return BackendRequestTimings{}
	}
	return c.apiTransport.BackendRequestTimings()
}

func (c *TestOptimizationClient) StoreCacheAndExit() {
	repositorySettings := c.GetSettings()
	if repositorySettings != nil {
		slog.Debug("Repository settings", "itr_enabled", repositorySettings.ItrEnabled, "tests_skipping", repositorySettings.TestsSkipping)
	}

	if c.apiTransport != nil {
		if err := c.cacheManager.StoreRepositorySettings(c.apiTransport.GetSettingsRawResponse()); err != nil {
			slog.Warn("Failed to store repository settings cache", "error", err)
		}

		if err := c.cacheManager.StoreKnownTestsCache(c.apiTransport.GetKnownTestsRawResponse()); err != nil {
			slog.Warn("Failed to store known tests cache", "error", err)
		}

		if err := c.cacheManager.StoreTestManagementTestsCache(c.apiTransport.GetTestManagementTestsRawResponse()); err != nil {
			slog.Warn("Failed to store test management tests cache", "error", err)
		}
	}

	c.exitTestOptimization()
}

func (c *TestOptimizationClient) ensureTestOptimizationSessionInitialized() {
	c.initializationOnce.Do(func() {
		slog.SetLogLoggerLevel(slog.LevelInfo)
		if traceDebugEnabled() {
			slog.SetLogLoggerLevel(slog.LevelDebug)
		}

		slog.Debug("testoptimization: initializing")

		_ = os.Setenv(constants.TestOptimizationEnabledEnvironmentVariable, "1")
		_ = os.Setenv("DD_TRACE_SAMPLE_RATE", "1")

		ciTags := environment.GetCITags()
		if _, ok := ciTags[constants.GitRepositoryURL]; !ok {
			slog.Debug("testoptimization: git repository URL tag was not detected")
		}
	})
}

func traceDebugEnabled() bool {
	return utils.BoolEnv("DD_TRACE_DEBUG", false)
}

func (c *TestOptimizationClient) ensureSettingsInitialization(serviceName string) *api.SettingsResponseData {
	c.settingsOnce.Do(func() {
		slog.Debug("testoptimization: initializing settings")
		defer slog.Debug("testoptimization: settings initialization complete")

		testOptimizationTransport := c.ensureAPITransport(serviceName)
		if testOptimizationTransport == nil {
			slog.Error("testoptimization: error getting the test optimization API client")
			c.unanswered = errors.New("no Datadog connection")
			return
		}

		uploadChannel := c.uploadRepositoryChangesAsync()
		waitUpload := func(timeout time.Duration) bool {
			select {
			case <-uploadChannel:
				return true
			case <-time.After(timeout):
				slog.Warn("testoptimization: timeout waiting for upload repository changes")
				return false
			}
		}
		waitUploadFactory := func(timeout time.Duration) func() {
			return func() { waitUpload(timeout) }
		}

		ciSettings, err := testOptimizationTransport.GetSettings()
		if err != nil || ciSettings == nil {
			if err != nil {
				slog.Error("testoptimization: error getting test optimization settings", "error", err.Error())
			} else {
				slog.Error("testoptimization: error getting test optimization settings")
			}
			c.unanswered = settingsError(err)
			slog.Debug("testoptimization: no need to wait for the git upload to finish")
			c.pushTestOptimizationCloseAction(waitUploadFactory(time.Minute))
			return
		}

		if ciSettings.RequireGit {
			slog.Debug("testoptimization: waiting for the git upload to finish and repeating the settings request")
			if !waitUpload(time.Minute) {
				slog.Error("testoptimization: error getting test optimization settings due to timeout")
				c.unanswered = errors.New("settings: timed out waiting for the git upload Datadog requires")
				return
			}
			ciSettings, err = testOptimizationTransport.GetSettings()
			if err != nil || ciSettings == nil {
				if err != nil {
					slog.Error("testoptimization: error getting test optimization settings", "error", err.Error())
				} else {
					slog.Error("testoptimization: error getting test optimization settings")
				}
				c.unanswered = settingsError(err)
				return
			}
		}

		applyEnvironmentOverrides(ciSettings)

		slog.Debug("testoptimization: no need to wait for the git upload to finish")
		c.pushTestOptimizationCloseAction(waitUploadFactory(time.Minute))
		c.settings = ciSettings
	})

	return c.settings
}

// settingsError is a settings request that failed with err, or answered nothing when err is nil.
func settingsError(err error) error {
	if err == nil {
		return errors.New("settings: empty answer")
	}
	return fmt.Errorf("settings: %w", err)
}

func (c *TestOptimizationClient) ensureAPITransport(serviceName string) api.Transport {
	if c.apiTransport != nil {
		return c.apiTransport
	}
	if c.newAPITransport == nil {
		return nil
	}
	c.apiTransport = c.newAPITransport(serviceName, c.testSkippingLevel)
	return c.apiTransport
}

func applyEnvironmentOverrides(ciSettings *api.SettingsResponseData) {
	if !ciSettings.KnownTestsEnabled {
		ciSettings.EarlyFlakeDetection.Enabled = false
	}

	if ciSettings.FlakyTestRetriesEnabled && !utils.BoolEnv(constants.TestOptimizationFlakyRetryEnabledEnvironmentVariable, true) {
		slog.Warn("testoptimization: flaky test retries was disabled by the environment variable")
		ciSettings.FlakyTestRetriesEnabled = false
	}

	if ciSettings.TestManagement.Enabled && !utils.BoolEnv(constants.TestOptimizationManagementEnabledEnvironmentVariable, true) {
		slog.Warn("testoptimization: test management was disabled by the environment variable")
		ciSettings.TestManagement.Enabled = false
	}

	testManagementAttemptToFixRetriesEnv := utils.IntEnv(constants.TestOptimizationAttemptToFixRetriesEnvironmentVariable, -1)
	if testManagementAttemptToFixRetriesEnv != -1 {
		ciSettings.TestManagement.AttemptToFixRetries = testManagementAttemptToFixRetriesEnv
	}
}

func (c *TestOptimizationClient) ensureTestOptimizationInitialized() {
	c.testOptimizationOnce.Do(func() {
		slog.Debug("testoptimization: initializing test optimization")
		defer slog.Debug("testoptimization: test optimization initialization complete")

		currentSettings := c.GetSettings()
		if currentSettings == nil || c.apiTransport == nil {
			return
		}

		var skippablesCorrelationID string
		var skippablesErr, testManagementErr error

		var wg sync.WaitGroup

		if currentSettings.KnownTestsEnabled {
			wg.Add(1)
			go func() {
				defer wg.Done()
				result, err := c.apiTransport.GetKnownTests()
				if err != nil {
					slog.Error("testoptimization: error getting test optimization known tests data", "err", err.Error())
				} else if result != nil {
					c.knownTests = result
					slog.Debug("testoptimization: known tests data loaded.")
				}
			}()
		}

		if currentSettings.TestsSkipping {
			wg.Add(1)
			go func() {
				defer wg.Done()
				correlationID, result, err := c.apiTransport.GetSkippableTests()
				if err != nil {
					slog.Error("testoptimization: error getting test optimization skippable tests", "err", err.Error())
					skippablesErr = fmt.Errorf("skippable tests: %w", err)
				} else {
					c.skippables = result
					skippablesCorrelationID = correlationID
				}
			}()
		}

		if currentSettings.TestManagement.Enabled {
			wg.Add(1)
			go func() {
				defer wg.Done()
				result, err := c.apiTransport.GetTestManagementTests()
				if err != nil {
					slog.Error("testoptimization: error getting test optimization test management tests", "err", err.Error())
					testManagementErr = fmt.Errorf("test management tests: %w", err)
				} else if result != nil {
					c.testManagementTests = result
					slog.Debug("testoptimization: test management loaded", "attemptToFixRetries", currentSettings.TestManagement.AttemptToFixRetries)
				}
			}()
		}

		wg.Wait()
		c.unanswered = errors.Join(c.unanswered, skippablesErr, testManagementErr)
		if skippablesCorrelationID != "" {
			slog.Debug("testoptimization: adding skippables correlation ID tag", "correlationID", skippablesCorrelationID)
			environment.AddCITagsMap(map[string]string{
				constants.ItrCorrelationIDTag: skippablesCorrelationID,
			})
		}
	})
}

func (c *TestOptimizationClient) pushTestOptimizationCloseAction(action testOptimizationCloseAction) {
	c.closeActionsMutex.Lock()
	defer c.closeActionsMutex.Unlock()
	c.closeActions = append([]testOptimizationCloseAction{action}, c.closeActions...)
}

func (c *TestOptimizationClient) exitTestOptimization() {
	slog.Debug("testoptimization: exiting")

	c.closeActionsMutex.Lock()
	defer c.closeActionsMutex.Unlock()
	defer func() {
		c.closeActions = []testOptimizationCloseAction{}
		slog.Debug("testoptimization: done.")
	}()
	for _, action := range c.closeActions {
		action()
	}
}

func (c *TestOptimizationClient) uploadRepositoryChangesAsync() chan struct{} {
	uploadChannel := make(chan struct{})
	go func() {
		defer close(uploadChannel)
		bytes, err := c.uploadRepositoryChanges()
		if err != nil {
			slog.Error("testoptimization: error uploading repository changes:", "error", err.Error())
		} else {
			slog.Debug("testoptimization: uploaded bytes in pack files", "count", bytes)
		}
	}()
	return uploadChannel
}

func (c *TestOptimizationClient) uploadRepositoryChanges() (bytes int64, err error) {
	if c.repositoryChangesUploader != nil {
		return c.repositoryChangesUploader()
	}

	return c.uploadRepositoryChangesFromGit()
}

func (c *TestOptimizationClient) uploadRepositoryChangesFromGit() (bytes int64, err error) {
	initialCommitData, err := c.getSearchCommits()
	if err != nil {
		return 0, fmt.Errorf("testoptimization: error getting the search commits response: %s", err)
	}

	if !initialCommitData.IsOk {
		return 0, nil
	}

	if !initialCommitData.hasCommits() {
		slog.Debug("testoptimization: no commits found")
		return 0, nil
	}

	if initialCommitData.hasCommits() && len(initialCommitData.missingCommits()) == 0 {
		slog.Debug("testoptimization: initial commit data has everything already, we don't need to upload anything")
		return 0, nil
	}

	hasBeenUnshallowed, err := c.gitCommands.UnshallowGitRepository()
	if err != nil || !hasBeenUnshallowed {
		if err != nil {
			slog.Warn(err.Error())
		}
		return c.sendObjectsPackFile(initialCommitData.LocalCommits[0], initialCommitData.missingCommits(), initialCommitData.RemoteCommits)
	}

	commitsData, err := c.getSearchCommits()
	if err != nil {
		return 0, fmt.Errorf("testoptimization: error getting the search commits response: %s", err)
	}

	if !commitsData.IsOk {
		return 0, nil
	}

	return c.sendObjectsPackFile(commitsData.LocalCommits[0], commitsData.missingCommits(), commitsData.RemoteCommits)
}

func (c *TestOptimizationClient) getSearchCommits() (*searchCommitsResponse, error) {
	selectedSHA := environment.GetCITags()[constants.GitCommitSHA]
	if selectedSHA == "" {
		return newSearchCommitsResponse(nil, nil, false), nil
	}
	localCommits := c.gitCommands.GetLocalGitCommitShas(selectedSHA)
	if len(localCommits) == 0 {
		slog.Debug("testoptimization: no local commits found")
		return newSearchCommitsResponse(nil, nil, false), nil
	}

	if c.apiTransport == nil {
		return newSearchCommitsResponse(nil, nil, false), nil
	}

	slog.Debug("testoptimization: local commits found", "count", len(localCommits))
	remoteCommits, err := c.apiTransport.GetCommits(localCommits)
	return newSearchCommitsResponse(localCommits, remoteCommits, true), err
}

func newSearchCommitsResponse(localCommits []string, remoteCommits []string, isOk bool) *searchCommitsResponse {
	return &searchCommitsResponse{
		LocalCommits:  localCommits,
		RemoteCommits: remoteCommits,
		IsOk:          isOk,
	}
}

func (r *searchCommitsResponse) hasCommits() bool {
	return len(r.LocalCommits) > 0
}

func (r *searchCommitsResponse) missingCommits() []string {
	var missingCommits []string
	for _, localCommit := range r.LocalCommits {
		if !slices.Contains(r.RemoteCommits, localCommit) {
			missingCommits = append(missingCommits, localCommit)
		}
	}

	return missingCommits
}

func (c *TestOptimizationClient) sendObjectsPackFile(commitSha string, commitsToInclude []string, commitsToExclude []string) (bytes int64, err error) {
	packFiles := c.gitCommands.CreatePackFiles(commitsToInclude, commitsToExclude)
	if len(packFiles) == 0 {
		slog.Debug("testoptimization: no pack files to send")
		return 0, nil
	}

	slog.Debug("testoptimization: sending pack file with missing commits", "count", packFiles) //nolint:gocritic // File list logging for debugging

	defer cleanupPackFiles(packFiles)

	return c.apiTransport.SendPackFiles(commitSha, packFiles)
}

func cleanupPackFiles(packFiles []string) {
	packDirectories := make(map[string]struct{})
	for _, packFile := range packFiles {
		_ = os.Remove(packFile)
		packDirectories[filepath.Dir(packFile)] = struct{}{}
	}
	for packDirectory := range packDirectories {
		_ = os.RemoveAll(packDirectory)
	}
}

func disabledTestsFromTestManagementData(testManagementTests *api.TestManagementTestsResponseDataModules) map[string]bool {
	disabledTests := make(map[string]bool)
	if testManagementTests == nil {
		return disabledTests
	}

	for module, suites := range testManagementTests.Modules {
		for suite, tests := range suites.Suites {
			for name, test := range tests.Tests {
				if !test.Properties.Disabled || test.Properties.AttemptToFix {
					continue
				}
				disabledTest := Test{
					Module: module,
					Suite:  suite,
					Name:   name,
				}
				disabledTests[disabledTest.FQN()] = true
			}
		}
	}

	return disabledTests
}
