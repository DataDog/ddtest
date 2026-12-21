// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package gotesting

import (
	"testing"
	"time"

	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/log"
)

// Leave time to publish completed attempts before testing's alarm or Bazel's
// outer timeout ends the process. An observed duration is an estimate, not a
// guarantee: a slower future attempt or a hard kill can still prevent flushing.
const retryFinalizationReserve = 100 * time.Millisecond

// Capture this before the consumer's TestMain. Go starts its own timeout at
// M.Run, whereas Bazel also counts the preparation that happens before it.
var retryBinaryStarted = time.Now()
var bazelRetryDeadline = captureBazelRetryDeadline(retryBinaryStarted, bazelTestTimeout, bazelTestOutputs, bazelTimeoutReserveSetting)

// Bazel's TEST_TIMEOUT clock starts before this binary does, and once the last
// sample ends the session still closes and writes its payloads, which Bazel
// then collects within the same timeout. None of that is measured here, so EFD
// stops this long before the budget ends: a tenth of it, at least this margin,
// but never more than half, so that short timeouts still admit samples.
const bazelRetryDeadlineMargin = 15 * time.Second

// The session closes after M.Run stops testing's alarm, so the margin counts
// from TEST_TIMEOUT. It is never shorter than Mini's timeout reserve (see
// lowerTestingTimeoutForBazel), so that the last sample ends before testing's
// lowered timeout fires; the default reserve is always the shorter.
func captureBazelRetryDeadline(start time.Time, timeout, outputs, reserveOverride string) time.Time {
	budget, ok := bazelTestBudget(timeout, outputs)
	if !ok {
		return time.Time{}
	}
	margin := min(max(bazelRetryDeadlineMargin, budget/10), budget/2)
	return start.Add(budget - max(margin, bazelTimeoutReserve(budget, reserveOverride)))
}

func boundedRetryDeadline(deadline time.Time, present bool, bazelDeadline time.Time) (time.Time, bool) {
	if !bazelDeadline.IsZero() && (!present || bazelDeadline.Before(deadline)) {
		return bazelDeadline, true
	}
	return deadline, present
}

func processRetryEFDReserve(baseline *processRetryLaunchBaseline) time.Duration {
	reserve := processRetryParentDeadlineReserve()
	if baseline == nil {
		return reserve
	}
	// Validated child timings describe its test body, excluding TestMain.
	// Each fresh child repeats that setup. Clamp before adding so an oversized
	// estimate cannot overflow into a smaller reservation.
	return reserve + min(max(baseline.startupDuration, 0), time.Duration(1<<63-1)-reserve)
}

func retryFitsDeadline(deadline time.Time, present bool, now time.Time, estimate, reserve time.Duration) bool {
	if !present {
		return true
	}
	remaining := deadline.Sub(now)
	return remaining > reserve && max(estimate, 0) < remaining-reserve
}

func retryEFDDeadlineStoppedAt(execOpts *executionOptions, now, bazelDeadline time.Time) bool {
	if execOpts.options.t == nil || !usesEfdRetrySemantics(execOpts.executionMetadata) {
		return false
	}
	deadline, present := execOpts.options.t.Deadline()
	deadline, present = boundedRetryDeadline(deadline, present, bazelDeadline)
	reserve := retryFinalizationReserve
	if execOpts.options.processRetryCoordinator != nil {
		reserve = max(reserve, processRetryEFDReserve(execOpts.processRetryLaunchBaseline))
	}
	if retryFitsDeadline(deadline, present, now, max(execOpts.initialDuration, execOpts.lastObservation.duration), reserve) {
		return false
	}
	execOpts.retryCount = 0
	log.Debug("gotesting: stopping EFD retries because the remaining test deadline cannot fit another observed attempt and finalization")
	return true
}

func retryContinuationStopped(execOpts *executionOptions) bool {
	return retryContinuationStoppedWithDeferredAdmission(execOpts, nil, nil, false)
}

func retryContinuationStoppedAfterAttempt(execOpts *executionOptions, completed *testing.T, execMeta *testExecutionMetadata) bool {
	return retryContinuationStoppedWithDeferredAdmission(execOpts, completed, execMeta, false)
}

func retryContinuationStoppedForDeferredAdmission(execOpts *executionOptions, completed *testing.T, execMeta *testExecutionMetadata) bool {
	return retryContinuationStoppedWithDeferredAdmission(execOpts, completed, execMeta, true)
}

func retryContinuationStoppedWithDeferredAdmission(execOpts *executionOptions, completed *testing.T, execMeta *testExecutionMetadata, allowDeferredFirstFailure bool) bool {
	if execOpts == nil || execOpts.options == nil {
		return false
	}
	failfastEnabled := execOpts.options.failfastEnabled
	if failfastEnabled == nil {
		failfastEnabled = retryAttemptFailfastEnabled
	}
	if !failfastEnabled() {
		return false
	}
	rawFailureObserved := (completed != nil && completed.Failed()) ||
		(execMeta != nil && execMeta.panicData != nil) ||
		(execOpts.retryAttemptGroup != nil && execOpts.retryAttemptGroup.hasLateFailure())
	deferredFirstAttempt := allowDeferredFirstFailure && execOpts.executionIndex == 0 &&
		execOpts.options.processRetryCoordinator != nil
	if rawFailureObserved && !deferredFirstAttempt {
		execOpts.rawAttemptFailureSeen = true
	}
	if execOpts.rawAttemptFailureSeen {
		execOpts.failfastRawFailure = true
		execOpts.retryCount = 0
		return true
	}
	nativeFailfastObserved := execOpts.options.nativeFailfastObserved
	if nativeFailfastObserved == nil {
		nativeFailfastObserved = func() bool {
			return retryAttemptNativeFailureObserved(execOpts.options.t)
		}
	}
	if nativeFailfastObserved() {
		execOpts.nativeFailfastStop = true
		execOpts.retryCount = 0
		return true
	}
	return false
}

// stopRetryGroupAfterRace applies Go's terminal race semantics to a fresh
// in-process retry group.
func stopRetryGroupAfterRace(execOpts *executionOptions, raceDetected bool) bool {
	if execOpts == nil || !raceDetected {
		return false
	}
	execOpts.rawAttemptFailureSeen = true
	execOpts.retryCount = 0
	return true
}

func logFreshRetryAttemptState(stage string, t *testing.T, result retryAttemptResult) {
	if !log.DebugEnabled() {
		return
	}
	name := "<nil>"
	failed := false
	skipped := false
	if t != nil {
		name = t.Name()
		failed = t.Failed()
		skipped = t.Skipped()
	}
	log.Debug(
		"gotesting: fresh retry attempt state stage=%s test=%q result_failed=%t result_skipped=%t test_failed=%t test_skipped=%t cleanup_observation=%d completion_phase=%d",
		stage,
		name,
		result.failed,
		result.skipped,
		failed,
		skipped,
		result.cleanupObservation,
		result.completionPhase,
	)
}

// executeFreshRetryAttemptIteration adapts the fresh testing.T runtime to the
// existing retry callbacks for supported top-level test layouts.
func executeFreshRetryAttemptIteration(execOpts *executionOptions) bool {
	var (
		currentIndex int
		execMeta     *testExecutionMetadata
		shouldRetry  bool
	)

	prepare := func(attempt *retryAttemptRoot) string {
		execOpts.executionIndex++
		currentIndex = execOpts.executionIndex
		if currentIndex > 0 {
			consumeFlakyRetryBudgetReservation(execOpts)
		}

		execMeta = createTestMetadata(attempt.test, nil)
		attempt.metadata = execMeta
		execMeta.flakyRetryBudgetReservation = execOpts.flakyRetryBudgetReservation
		execMeta.hasAdditionalFeatureWrapper = true
		execMeta.usesFreshRetryAttemptRuntime = true
		propagateTestExecutionMetadataFlags(execMeta, execOpts.originalExecutionMetadata)
		execMeta.isARetry = currentIndex > 0
		if execOpts.options.preExecMetaAdjust != nil {
			execOpts.options.preExecMetaAdjust(execMeta, currentIndex)
		}
		if execMeta.isARetry {
			execMeta.isLastRetry = execOpts.options.preIsLastRetry(execMeta, currentIndex, execOpts.retryCount)
		}
		execMeta.remainingRetries = execOpts.retryCount
		execMeta.isEfdInParallel = execOpts.efdBatchMetadataActive && usesEfdRetrySemantics(execMeta)
		return ""
	}

	complete := func(attempt *retryAttemptRoot, result retryAttemptResult) {
		localT := attempt.test
		observation := observeFreshRetryAttempt(currentIndex, result)
		observation.rootParallel = attempt.group.rootParallelWasObserved()
		execOpts.lastObservation = observation
		logFreshRetryAttemptState("complete", localT, result)
		if finalize := execMeta.retryAttemptFinalizer; finalize != nil {
			defer func() {
				execMeta.retryAttemptFinalizer = nil
				defer completeDeferredProcessRetryEvent(execMeta)
				finalize(result)
			}()
		}
		if execOpts.originalExecutionMetadata != nil {
			execOpts.originalExecutionMetadata.test = execMeta.test
		}
		if execMeta.test == nil && execMeta.identity != nil {
			log.Debug("execMeta.test nil for %s", execMeta.identity.FullName)
		}
		if execMeta.test != nil {
			currentSuite := execMeta.test.Suite()
			if execOpts.suite == nil && currentSuite != nil {
				execOpts.suite = currentSuite
			}
			if execOpts.module == nil && currentSuite != nil && currentSuite.Module() != nil {
				execOpts.module = currentSuite.Module()
			}
		}

		if observation.panicData != nil {
			localT.Fail()
			if execMeta.panicData == nil {
				execMeta.panicData = observation.panicData
				execMeta.panicStacktrace = string(observation.panicStack)
			}
		}
		if execMeta.panicData != nil && execOpts.panicExecutionMetadata == nil {
			execOpts.panicExecutionMetadata = execMeta
		}

		if currentIndex == 0 {
			recordFirstRetryAttemptDuration(execOpts, execMeta, observation.duration)
		}
		execOpts.retryCount--
		if execOpts.options.postPerExecution != nil {
			execOpts.options.postPerExecution(localT, execMeta, currentIndex, observation.duration)
		}
		execOpts.ptrToLocalT = localT
		execOpts.executionMetadata = execMeta
		if observation.nativeFatalRequired {
			execOpts.nativeFatalTrace = observation.terminalTrace
			execOpts.nativeFatalTraceReplay = observation.nativeFatalTraceReplay
			if observation.panicData != nil {
				execOpts.nativeFatalPanic = observation.panicData
			} else if observation.cleanupPanicData != nil {
				execOpts.nativeFatalPanic = observation.cleanupPanicData
			}
			execOpts.retryCount = 0
			shouldRetry = false
			execMeta.retryContinuationDecided = true
			execMeta.retryContinuationAdmitted = false
			return
		}
		if stopRetryGroupAfterRace(execOpts, observation.raceDetected) {
			shouldRetry = false
			execMeta.retryContinuationDecided = true
			execMeta.retryContinuationAdmitted = false
			return
		}
		if execMeta.ranNoAutoRetryDescendant.Load() {
			// Another attempt would run a //dd:test.no_auto_retry test again.
			execOpts.retryCount = 0
			shouldRetry = false
			execMeta.retryContinuationDecided = true
			execMeta.retryContinuationAdmitted = false
			return
		}
		shouldRetry = reserveRetryBudgetIfNeeded(execOpts, localT, execMeta, currentIndex)
		execMeta.retryContinuationDecided = true
		execMeta.retryContinuationAdmitted = shouldRetry
		if shouldRetry && currentIndex == 0 && !isProcessRetryChild() {
			execOpts.deferredQueued = enqueueDeferredProcessRetryGroup(execOpts)
			if execOpts.deferredQueued && deferredProcessRetryFirstFailureIsIrreversible(execMeta, observation) {
				execOpts.options.t.Fail()
			} else if !execOpts.deferredQueued && retryContinuationStoppedAfterAttempt(execOpts, localT, execMeta) {
				shouldRetry = false
				execMeta.retryContinuationAdmitted = false
			}
		}
	}

	_, _, reason := runFreshRetryAttemptInGroupWithCallbacks(
		execOpts.retryAttemptGroup,
		prepare,
		execOpts.options.targetFunc,
		complete,
	)
	if reason != "" {
		log.Debug("runTestWithRetry: fresh retry attempt creation stopped: %s", reason)
		execOpts.retryCount = 0
		if execOpts.executionIndex < 0 {
			runRetryAttemptCapabilityFallback(execOpts.options, reason)
			execOpts.capabilityFallbackCompleted = true
		}
		return false
	}
	return shouldRetry
}

func deferredProcessRetryFirstFailureIsIrreversible(meta *testExecutionMetadata, observation retryAttemptObservation) bool {
	return meta != nil && observation.failed && meta.isAttemptToFix && !meta.isDisabled && !meta.isQuarantined
}
