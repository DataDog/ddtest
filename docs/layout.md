# DDTest Plan File Layout

`ddtest plan` writes a `.testoptimization/` directory in the current working
directory. Copy this directory from the planning job to every CI job that runs
`ddtest run` or consumes DDTest's plan file lists.

Most integrations should treat `.testoptimization/` as a generated artifact. The
stable files for external consumers are the manifest, the plan file lists under
`.testoptimization/runner/`, the GitHub Actions matrix file, CircleCI continuation
parameters, and the HTTP cache.
Files under `runner/cache/` and `tests-discovery/` are documented for
troubleshooting, but they are DDTest implementation details.

## Directory Tree

```text
.testoptimization/
  manifest.txt
  plan-metadata.json
  runner/
    test-files.txt
    parallel-runners.txt
    skippable-percentage.txt
    tests-split/
      runner-0
      runner-1
      ...
    cache/
      test_suite_durations.json
  github/
    config
  circleci/
    parameters.json
  cache/
    http/
      settings.json
      known_tests.json
      skippable_tests.json
      test_management.json
  tests-discovery/
    tests.json
```

Some files are conditional. For example, `github/config` is only written when
DDTest detects GitHub Actions, `circleci/parameters.json` is only written when
CircleCI is detected, and individual `cache/http/*.json` files are only written
when the corresponding Datadog Test Optimization data is available.

## Manifest

### `.testoptimization/manifest.txt`

Plain text file containing the plan layout version.

```text
1
```

DDTest sets `TEST_OPTIMIZATION_MANIFEST_FILE` for worker processes to point at
this file unless that environment variable is already set.

### `.testoptimization/plan-metadata.json`

Internal metadata captured by `ddtest plan` for tracing libraries. DDTest always
writes this file, independently of the optional HTTP cache. Its `tags` object
contains the final `test.parallelization.plan.*` tracer tags derived from the
planning job's CI identity. The mapping is defined by DDTest in the
[planning-job correlation reference](running.md#planning-job-correlation).
All values are strings; when no planning CI fields are available, `tags` is `{}`.

```json
{
  "tags": {
    "test.parallelization.plan.provider.name": "gitlab",
    "test.parallelization.plan.job.id": "101",
    "test.parallelization.plan.job.url": "https://gitlab.example.com/project/-/jobs/101"
  },
  "file_split": {"over": "30s", "applied": false, "reason": "test_filter_missing"}
}
```

`file_split` is present only with `--split-files-over`. `applied: true` means
long files were split (there may have been none). `applied: false` comes with a
`reason`:

- `no_test_durations`: `--durations-file` has no `files` section.
- `not_pytest`: the framework is not pytest.
- `test_filter_missing`: ddtrace has no `--ddtrace-test-filter` option.
- `test_filter_check_failed`: `pytest --help` failed.

`ddtest run` passes this file's absolute path through the private
`_DD_TEST_PARALLELIZATION_METADATA_FILE` runtime parameter. This locator is
independent of custom HTTP-cache manifest locations.

This is an internal DDTest-to-library interface and may change or be removed
without notice. Applications and CI configuration should not modify or depend on
its contents. Libraries only read it when `_DD_TEST_PARALLELIZATION_ENABLED` is
true, accept string-valued `test.parallelization.plan.*` tags, and preserve the
execution job's normal CI tags. The enabled tag comes from the runtime marker;
it is not stored in the file. Missing or corrupt data leaves only the enabled tag.

## Plan Files

### `.testoptimization/runner/test-files.txt`

Newline-delimited list of runnable test files. Paths are relative to the
directory where `ddtest plan` ran. The file has a trailing newline when it is not
empty. Files are in collection order, the order in which discovery found them.

```text
spec/models/user_spec.rb
spec/services/checkout_spec.rb
```

This is the main file to feed into another runner when you do not want DDTest to
execute tests itself.

### `.testoptimization/runner/parallel-runners.txt`

Plain text integer with the selected parallelism count. In CI-node mode, this is
the CI node count. In a single-node run, this is the worker count. There is no
percent sign or extra JSON wrapper. This remains positive for compatibility even
when there are no runnable files. Use the CI `has_tests` signal to gate workers.

```text
8
```

### `.testoptimization/runner/skippable-percentage.txt`

Plain text decimal percentage of test time skipped by Test Impact Analysis,
formatted with two decimal places and no `%` suffix.

```text
42.75
```

### `.testoptimization/runner/tests-split/runner-N`

Newline-delimited list of runnable test files assigned to index `N`, where `N`
is zero-indexed. DDTest writes one file for each planned CI node or worker from
`runner-0` through `runner-(parallelism - 1)`. Files are assigned by weight,
then listed in collection order, like `test-files.txt`. The parts of a split
file stay in their file's place.

```text
spec/models/user_spec.rb
spec/services/checkout_spec.rb
```

Use these files when your CI already fans out jobs and each CI node should run
only its assigned files. `ddtest run --ci-node N` reads `runner-N`.

## GitHub Actions Matrix

### `.testoptimization/github/config`

GitHub Actions output file. It contains a single `matrix=` assignment whose
value is compact JSON.

```text
matrix={"include":[{"ci_node_index":0,"ci_node_total":2},{"ci_node_index":1,"ci_node_total":2}]}
```

When `ddtest plan` runs in GitHub Actions, DDTest also appends the same
`matrix=...` assignment to `$GITHUB_OUTPUT`. Give the plan step an `id`, then
use the matching `steps.<id>.outputs.matrix` value in the job output. DDTest also
appends `has_tests=true` or `has_tests=false` to `$GITHUB_OUTPUT`. This signal is
not added to the legacy single-assignment `github/config` file. Gate the worker
job on `needs.<plan-job>.outputs.has_tests == 'true'` as shown in the
[GitHub Actions example](examples/github-actions.md):

```yaml
- id: dd_plan
  run: bin/ddtest plan
```

The resulting matrix entries expose:

| Field | Description |
| --- | --- |
| `ci_node_index` | Zero-indexed CI node number to pass to `ddtest run --ci-node`. |
| `ci_node_total` | Total number of CI nodes DDTest selected. |

## CircleCI Continuation Parameters

### `.testoptimization/circleci/parameters.json`

JSON object for the continuation orb's `parameters` argument:

```json
{"parallelism": 2, "has_tests": true}
```

`parallelism` matches `runner/parallel-runners.txt`. `has_tests` is a boolean
indicating whether any files remain runnable after planning. Pass this file to
`continuation/continue`, declare both pipeline parameters in the continuation
configuration, and gate the test workflow with
`when: << pipeline.parameters.has_tests >>`. See the
[CircleCI example](examples/circleci.md).

For both CI providers, `has_tests=false` describes a successful plan with no
runnable files. Fatal discovery errors and CI-output write failures fail planning
rather than publishing a successful empty plan. Existing workflows need the
documented conditions to skip worker allocation; runner counts and split
artifacts retain their existing behavior.

## Datadog HTTP Cache

### `.testoptimization/cache/http/*.json`

These files contain Datadog Test Optimization JSON cache data used by Datadog
libraries during test execution.

| File | Contents |
| --- | --- |
| `settings.json` | Repository Test Optimization settings. |
| `known_tests.json` | Known tests data. |
| `skippable_tests.json` | Skippable tests data for the runtime tags used by the plan. |
| `test_management.json` | Flaky test management data. |

These cache files are only for Datadog libraries.

## DDTest Private Cache

### `.testoptimization/runner/cache/test_suite_durations.json`

DDTest-private JSON cache used to carry planning data from `ddtest plan` to
`ddtest run`. It is useful for debugging, but it is not intended as a stable
integration contract.

Top-level shape:

```json
{
  "testSuiteDurations": {
    "module-name": {
      "suite-name": {
        "source_file": "spec/models/user_spec.rb",
        "duration": {
          "p50": "1200",
          "p90": "1800"
        }
      }
    }
  },
  "suiteAggregates": {
    "[\"module-name\",\"suite-name\"]": {
      "module": "module-name",
      "suite": "suite-name",
      "sourceFile": "spec/models/user_spec.rb",
      "totalDuration": 1200,
      "estimatedDuration": 1200,
      "durationSource": "known",
      "numTests": 3,
      "numTestsSkipped": 1
    }
  },
  "suitesBySourceFile": {
    "spec/models/user_spec.rb": [
      {
        "module": "module-name",
        "suite": "suite-name"
      }
    ]
  },
  "testFileWeights": {
    "spec/models/user_spec.rb": 1200
  },
  "testFileDurationSources": {
    "spec/models/user_spec.rb": "known"
  },
  "runInfo": {
    "service": "my-service",
    "repository": "https://github.com/example/repo.git",
    "commit": "abc123",
    "branch": "main",
    "platform": "ruby",
    "framework": "rspec",
    "osTags": {
      "os.platform": "linux"
    },
    "runtimeTags": {
      "runtime.name": "ruby",
      "runtime.version": "3.3.0"
    }
  }
}
```

`testFileWeights` values are integer millisecond weights used for parallelism
selection. `totalDuration` and `estimatedDuration` preserve DDTest's internal
duration estimate for the suite aggregate.

`durationSource` is `known` when Datadog duration data was available and
`default` when DDTest fell back to its local estimate.

## Test Discovery File

### `.testoptimization/tests-discovery/tests.json`

JSON stream produced by framework discovery. Each line is one JSON object.

```json
{"name":"validates email","suite":"User","module":"rspec","parameters":"{}","suiteSourceFile":"spec/models/user_spec.rb"}
{"name":"creates checkout","suite":"Checkout","module":"rspec","parameters":"{}","suiteSourceFile":"spec/services/checkout_spec.rb"}
```

Fields:

| Field | Description |
| --- | --- |
| `name` | Test name reported by the framework. |
| `suite` | Test suite name reported by the framework. |
| `module` | Framework module name, such as `rspec`, `minitest`, `pytest`, `cypress`, `jest`, `mocha`, `playwright`, or `vitest`. |
| `parameters` | Serialized test parameters. |
| `suiteSourceFile` | Source file containing the suite. |

This file is an intermediate discovery output. Prefer
`.testoptimization/runner/test-files.txt` or `tests-split/runner-N` for custom
execution.
