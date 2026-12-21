# Running DDTest

## Terminology

- A **runner** is a program that runs tests. DDTest is a runner, and DDTest can
  also produce file lists for other runners.
- A **CI node** is one CI execution environment, such as a GitHub Actions job
  executor, CircleCI parallel container, Kubernetes pod, VM, or local machine.
- A **worker** is a test process started by DDTest to execute tests. One CI node
  can run one worker or several workers.

`ddtest plan` decides how many CI nodes or local workers are useful and assigns
test files to them. `ddtest run --ci-node N` runs the files assigned to CI node
`N`; inside that CI node, `--ci-node-workers` controls how many worker processes
DDTest starts.

## Planning Prerequisites

`ddtest plan` does not require a Datadog tracer on Ruby, Python, or JavaScript.
Runtime tag probes use the language's built-in APIs. The Ruby probe mirrors the
Datadog library's CRuby expressions, with compatibility tests comparing the
values against the library.

Ruby and Python can use an installed tracer for full test discovery. Without
one, normal planning falls back to file discovery. If you enable
`--strict-discovery`, a failure of full discovery remains an error.
`ddtest run` still validates the tracer before executing tests.

To supply the execution environment's exact tags, provide all five OS and
runtime tags with `--runtime-tags`. A complete set skips the runtime tag probe;
partial overrides continue to merge onto detected values:

```bash
ddtest plan --runtime-tags '{"os.platform":"linux","os.architecture":"x86_64","os.version":"6.8.0","runtime.name":"ruby","runtime.version":"3.4.1"}'
```

Use values from the environment that will execute the tests. Framework discovery
may still need that framework and its runtime installed in the planning job.

## Single CI Node

```bash
ddtest run --platform ruby --framework rspec
```

For Python/pytest:

```bash
ddtest run --platform python --framework pytest
```

For JavaScript/Jest:

```bash
ddtest run --platform javascript --framework jest
```

For JavaScript/Vitest:

```bash
ddtest run --platform javascript --framework vitest
```

For JavaScript/Mocha:

```bash
ddtest run --platform javascript --framework mocha
```

For JavaScript/Cypress:

```bash
ddtest run --platform javascript --framework cypress
```

For JavaScript/Playwright:

```bash
ddtest run --platform javascript --framework playwright
```

For JavaScript/Cucumber:

```bash
ddtest run --platform javascript --framework cucumber
```

DDTest streams test stdout and stderr, but test execution is non-interactive.
Worker stdin is connected to the null device, so accidental reads receive EOF.
Prompts, interactive debuggers, and other commands that require stdin are not
supported.

On one CI node, the default `--min-parallelism` and `--max-parallelism` equal
the available physical CPU core count, so DDTest can start one worker per
physical core without defaulting to one worker per hyperthread.

## Multiple CI Nodes

Run `ddtest plan` once, share the `.testoptimization/` folder to all CI nodes,
then on each CI node run only its assigned files:

```bash
ddtest run --platform ruby --framework rspec --ci-node <CI_NODE_INDEX>
```

For Python/pytest:

```bash
ddtest run --platform python --framework pytest --ci-node <CI_NODE_INDEX>
```

For JavaScript/Jest:

```bash
ddtest run --platform javascript --framework jest --ci-node <CI_NODE_INDEX>
```

For JavaScript/Vitest:

```bash
ddtest run --platform javascript --framework vitest --ci-node <CI_NODE_INDEX>
```

For JavaScript/Mocha:

```bash
ddtest run --platform javascript --framework mocha --ci-node <CI_NODE_INDEX>
```

For JavaScript/Cypress:

```bash
ddtest run --platform javascript --framework cypress --ci-node <CI_NODE_INDEX>
```

For JavaScript/Playwright:

```bash
ddtest run --platform javascript --framework playwright --ci-node <CI_NODE_INDEX>
```

For JavaScript/Cucumber:

```bash
ddtest run --platform javascript --framework cucumber --ci-node <CI_NODE_INDEX>
```

In CI-node mode, DDTest uses one local worker by default so database and other
per-worker resources stay easy to isolate. To fan out within each CI node, set
`--ci-node-workers` to a positive integer, or use `--ci-node-workers ncpu` to
use the node's available physical CPU cores.

## Worker Environment

`--worker-env` supports `{{nodeIndex}}` and `{{workerIndex}}` placeholders.
`{{nodeIndex}}` is the CI node index from `--ci-node` or
`DD_TEST_OPTIMIZATION_RUNNER_CI_NODE`; in single-node runs, it is `0`.
`{{workerIndex}}` is the worker process index within the current CI node,
starting at `0`.

If a CI node uses multiple workers, each worker receives the same
`{{nodeIndex}}` value and a different `{{workerIndex}}` value.

```bash
ddtest run \
  --platform ruby \
  --framework rspec \
  --worker-env "DATABASE_NAME_TEST=app_test{{nodeIndex}}_{{workerIndex}}"
```

DDTest automatically sets `DD_TEST_SESSION_NAME` for each worker to
`<DD_SERVICE>-node-<nodeIndex>-worker-<workerIndex>` when the variable is not
already set. If you set `DD_TEST_SESSION_NAME` yourself, DDTest preserves it and
expands the same `{{nodeIndex}}` and `{{workerIndex}}` placeholders before
starting each worker.

### Planning-job correlation

`ddtest plan` records the planning job's CI identity in
`.testoptimization/plan-metadata.json`. Upload and download the complete
`.testoptimization` artifact as usual to carry these values between jobs.
This file is written in every planning mode, independently of the HTTP cache.

`ddtest run` sets `_DD_TEST_PARALLELIZATION_ENABLED=true` and an absolute
`_DD_TEST_PARALLELIZATION_METADATA_FILE` path for every test worker, including
single-worker runs. The file locator points at the generated planning metadata,
independently of any custom `TEST_OPTIMIZATION_MANIFEST_FILE` setting. DDTest
preserves custom manifests for their existing HTTP-cache use.

Supporting tracing libraries read the explicit metadata file. When no metadata
locator is supplied, they look for `plan-metadata.json` alongside the manifest
identified by `TEST_OPTIMIZATION_MANIFEST_FILE` (or its
`DD_TEST_OPTIMIZATION_MANIFEST_FILE` alias), falling back to `.testoptimization/`
in the current working directory when no manifest location is supplied.
DDTest does not inject individual planning metadata environment variables.
Retired `_DD_TEST_PARALLELIZATION_PLAN_*` values supplied through the process or
worker environment are cleared before execution, so older tracing libraries
cannot use a stale planning identity.

> **Internal interface:** These runtime parameters and the metadata file are
> managed by DDTest and are documented for reference only. They are not part of
> the public configuration API and may change or be removed without notice. Do not
> set, modify, or depend on them in application code or CI configuration.

The marker produces `test.parallelization.enabled:true`. DDTest maps the planning
CI identity to final tracer tags in the file's `tags` object. Libraries apply these
string-valued `test.parallelization.plan.*` tags directly:

| Planning CI tag | Artifact / tracer tag |
| --- | --- |
| `ci.provider.name` | `test.parallelization.plan.provider.name` |
| `ci.job.id` | `test.parallelization.plan.job.id` |
| `ci.job.name` | `test.parallelization.plan.job.name` |
| `ci.job.url` | `test.parallelization.plan.job.url` |
| `ci.pipeline.id` | `test.parallelization.plan.pipeline.id` |
| `ci.pipeline.name` | `test.parallelization.plan.pipeline.name` |
| `ci.pipeline.display_name` | `test.parallelization.plan.pipeline.display_name` |
| `ci.pipeline.number` | `test.parallelization.plan.pipeline.number` |
| `ci.pipeline.url` | `test.parallelization.plan.pipeline.url` |
| `ci.stage.name` | `test.parallelization.plan.stage.name` |

These tags apply to sessions, modules, suites, and individual tests. The execution
job retains its normal `ci.*` tags. Missing fields are omitted. If the file is
missing, unreadable, or corrupt, supporting libraries still set the enabled tag
and omit the planning identity. Older artifacts without this file are supported.

### Recording payloads as files

On a machine that can't reach Datadog, `--record-payloads <dir>` (or
`DD_TEST_OPTIMIZATION_RUNNER_RECORD_PAYLOADS`) saves the workers' Test
Optimization payloads as files instead of sending them:

```bash
ddtest run --ci-node 3 --record-payloads /tmp/payloads
```

DDTest serves a local stand-in for the Datadog Agent on a free `127.0.0.1`
port. For every worker it sets `DD_TRACE_AGENT_URL` to it and
`DD_CIVISIBILITY_AGENTLESS_ENABLED` to `false`, and it unsets
`DD_TEST_OPTIMIZATION_PAYLOADS_IN_FILES`, overriding `--worker-env` and the
environment. The tracing libraries keep their normal agent mode and send
what they send in CI. DDTest writes the `citestcycle` and `citestcov` EVP
payloads as JSON, and the libraries' telemetry as sent, under `tests/`,
`coverage/` and `telemetry/`. This is the layout of the libraries' Bazel
payload-files mode, so one uploader handles both. Configuration requests are
answered from the plan's HTTP cache, or with every feature off when there is
no cache. Git uploads are answered as if Datadog already had the commits.
Nothing else is recorded, including coverage-report uploads.

Every other request, such as the tests' own traces, stats, remote
configuration, coverage-report uploads and other EVP requests, goes to the
agent the workers would have reached without the recorder. That is the
`DD_TRACE_AGENT_URL` from `--worker-env` or the environment, otherwise
`DD_AGENT_HOST` and `DD_TRACE_AGENT_PORT` (`localhost` and `8126` for the
one left out). `--record-payloads-upstream` (or
`DD_TEST_OPTIMIZATION_RUNNER_RECORD_PAYLOADS_UPSTREAM`) names another agent,
`http://host:port`, `https://host:port` or `unix:///path/to/socket`, or
`none`.

- The recorder's `/info` is the agent's, with `/evp_proxy/v2/` and
  `/evp_proxy/v4/` added when the agent lists neither. The telemetry it
  records is forwarded too.
- An agent that doesn't answer, or doesn't start answering within 20
  seconds, leaves forwarded requests with `502 Bad Gateway`, and the
  payloads are still recorded.
- Without an agent, the recorder answers the other requests with
  `404 Not Found`.
- When `--worker-env` gives each worker its own agent with an index
  placeholder, or names an agent URL with credentials, a path or a query,
  DDTest logs a warning and forwards nothing.
- When the agent is at `http://localhost:<port>`, the workers get
  `http://localhost` and the recorder's port. A test that derives another
  endpoint from the agent's host then still sees `localhost`.

After the workers finish, DDTest waits up to 30 seconds for the payloads in
progress. These cases fail with `run_payload_recorder_failed`:

- The directory can't be created, or `--record-payloads-upstream` isn't
  `none` or an agent's URL. The run stops before any test.
- A payload can't be saved, such as on a full disk. The run fails once the
  workers finish, so it never passes with payloads missing.

### Recording payloads with your own launcher

When the CI job starts the tests itself, with `tox`, `riot`, a wrapper
script or another launcher, `ddtest record` serves the same recorder on its
own, until it gets `SIGTERM` or `SIGINT`:

```bash
ddtest record --payloads-dir /tmp/payloads --listen 127.0.0.1:8126 &
DD_TRACE_AGENT_URL=http://127.0.0.1:8126 DD_CIVISIBILITY_AGENTLESS_ENABLED=false tox -e py312
kill -TERM %1 && wait %1
```

It records, answers and lays out the payloads as `ddtest run
--record-payloads` does. The launcher sets the tests' environment, since
`ddtest record` starts no test.

- `--payloads-dir` (required) receives the `tests/`, `coverage/` and
  `telemetry/` files.
- `--listen` is the TCP address, `host:port`. The default,
  `127.0.0.1:0`, picks a free port. There is no Unix socket.
- `--plan-dir` is the plan's directory, `.testoptimization` by default.
  Configuration requests are answered from its `cache/http`, or with every
  feature off when it has none.
- `--upstream` is the agent that gets every request the recorder doesn't
  record: `http://host:port`, `https://host:port`, `unix:///path/to/socket`,
  or `none`, the default. Unlike `ddtest run`, `record` doesn't take the
  agent from its environment, because the launcher points that environment at
  the recorder.

Once it listens, `ddtest record` logs `Offline agent listening` with the
`address`, and prints its agent URL, such as `http://127.0.0.1:8126`, as
the only line on stdout. On `SIGTERM` or `SIGINT`, it stops accepting
requests, waits up to 30 seconds for the payloads in progress, and exits 0.
It exits 1 when the directory can't be created, the address can't be
listened on, `--upstream` isn't `none` or an agent's URL, or a payload
couldn't be saved.

## Custom Commands

Use `--command` to override the framework's default base test command where
supported. DDTest applies this override to RSpec run and full
discovery, Minitest run and full discovery, Cucumber, Cypress, Jest, Mocha,
and Playwright run and file discovery, and pytest run and discovery
(since 1.7.0):

```bash
ddtest run --platform ruby --framework rspec --command "bundle exec rspec --profile"
```

For JavaScript/Jest, DDTest automatically appends `--listTests` during planning
and `--runTestsByPath <files>` during execution:

```bash
ddtest run --platform javascript --framework jest --command "pnpm jest --runInBand"
```

For JavaScript/Mocha, the command must invoke Mocha directly. DDTest loads its
effective configuration, discovers files without loading test modules, and
replaces configured `spec` entries with each worker's assigned files:

```bash
ddtest run --platform javascript --framework mocha --command "pnpm exec mocha --parallel"
```

`plan` and `run` use Vitest’s direct Node API integration and do not accept `--command`.
For validation, `testdrive --command "npx vitest run --config ci.ts"` preserves
the actual CLI path. To validate ddtest’s runner instead, use
`testdrive --command "ddtest run --framework vitest --vitest-config ci.ts"`.
Testdrive records the execution path and verifies each worker’s exact file
assignment in a disposable copy; customer plans are preserved.
Use `--vitest-config` to select a configuration file; see
[Vitest integration](#vitest-integration) for migration instructions.

For JavaScript/Cypress, the command must invoke Cypress directly. DDTest keeps
configuration options such as `--project`, `--config-file`, `--config`,
`--component`, and `--e2e` during discovery and execution, and replaces any
configured `--spec` value with each worker's assigned specs:

```bash
ddtest run --platform javascript --framework cypress --command "pnpm exec cypress run --component"
```

For JavaScript/Playwright, the command must invoke `playwright test` directly.
DDTest keeps configuration and selection options during native discovery and
replaces positional file filters with each worker's assigned files:

```bash
ddtest run --platform javascript --framework playwright --command "pnpm exec playwright test --config apps/web/playwright.config.ts --project chromium"
```

For JavaScript/Cucumber, the command must invoke `cucumber-js` directly. DDTest
uses its profiles, configuration, paths, tags, and name filters for discovery,
then replaces positional feature paths with each worker's assigned files:

```bash
ddtest run --platform javascript --framework cucumber --command "pnpm exec cucumber-js features/v1/*.feature --profile ci"
```

Keep framework options in `--command`; DDTest supplies the selected test files
and discovery flags. A wrapper's separator before the framework executable is
preserved, for example `--command "npx -- jest --runInBand"`.

A framework's own `--` ends its options. Discovery flags are inserted before
that marker; during execution, DDTest replaces the positional file selection
after it with the selected files. For example:

```bash
ddtest run --command "bundle exec rspec --tag smoke -- spec/models/"
```

The Cucumber adapter also replaces positional feature paths and rerun files
without requiring a separator. This does not add support for arbitrary scripts
or shell command chains.

For pytest, DDTest runs `python -m pytest <files>` by default. Since 1.7.0,
set `--command` to override the base command. For example, `--command pytest`
runs the `pytest` console script instead of `python -m pytest`. DDTest runs
`<command> <files>` and does not add `-m pytest`. To pass extra pytest flags
without changing the base command, use `PYTEST_ADDOPTS`. DDTest appends
`--ddtrace` to `PYTEST_ADDOPTS` so the `ddtrace` pytest plugin loads
automatically.

## Pytest Discovery

For Python/pytest, DDTest discovers test files using this priority:

1. `--tests-location` when set.
2. Pytest configuration from `pytest.ini`, `pyproject.toml`, `tox.ini`, or
   `setup.cfg`, using `testpaths` and `python_files`.
3. The built-in pattern `**/{test_*,*_test}.py`.

Pytest does not have an equivalent to RSpec's pattern flag, so DDTest resolves
the pattern to explicit file paths before invoking the configured pytest
command. The default is `python -m pytest`. Since 1.7.0, `--command` overrides
it.

## JavaScript Tracer Preloads

For `ddtest run`, DDTest selects the JavaScript tracer in this order:

1. Preserve an existing Datadog CI require in `NODE_OPTIONS`.
2. If no require is present, append `-r` with the path in `DD_TRACE_PACKAGE`.
3. If that variable is unset, append `-r dd-trace/ci/init`, resolved from the
   project, including loaders such as Yarn Plug'n'Play.

The selected preload is validated with Node.js before execution. An invalid
explicit preload or `DD_TRACE_PACKAGE` produces an error; DDTest does not
silently switch to another tracer. Planning does not validate or require it.

Runtime checks and test-file discovery remove the Datadog preload from
`NODE_OPTIONS` so those processes do not start tracing. Other Node options
and project loaders remain in place. Test workers receive the selected preload.
An action-installed tracer does not need to be added to `package.json` or
exposed through `NODE_PATH`.

## Jest Discovery And Instrumentation

For JavaScript/Jest, DDTest discovers test files with Jest's own `--listTests`
command. It uses this priority:

1. `--command` when set, with `--listTests` appended.
2. The local executable `node_modules/.bin/jest` when present.
3. `npx jest`.

Jest uses its own configuration and default test matching for `--listTests`.
When `--tests-location` or `--tests-exclude-pattern` is set, DDTest filters the
file list returned by Jest after discovery; it does not pass `--tests-location`
as Jest's `--testMatch`.

DDTest appends the selected tracer require to `NODE_OPTIONS` for worker processes
unless a package-name or absolute CI preload is already present. Existing
project loaders, such as Yarn Plug'n'Play, run before a preload DDTest adds.

## Cucumber Discovery And Instrumentation

DDTest is tested with `@cucumber/cucumber` 7 through 13. It discovers feature files
using Cucumber's own dry-run planner and stable Messages formatter. This honors
`cucumber.js`, `cucumber.cjs`, `cucumber.mjs`, JSON/YAML configuration on
versions that support it, selected profiles, positional paths and rerun files,
Gherkin dialects, `.feature.md`, and tag/name filters. DDTest selects only the
feature URIs referenced by planned test cases, so a file whose scenarios are
all filtered out is not added to the execution plan.

Discovery forces Cucumber's internal parallelism to zero, does not execute step
bodies, disables report publishing through `CUCUMBER_PUBLISH_ENABLED`, and
removes the Datadog CI preload from `NODE_OPTIONS`. Cucumber still loads its
configuration and support code as part of a normal dry run.

DDTest uses this command priority:

1. `--command` when set; it must invoke `cucumber-js` directly.
2. The local executable `node_modules/.bin/cucumber-js` when present.
3. `npx cucumber-js`.

During execution, DDTest removes positional feature paths, globs, line filters,
and rerun files from the base command and appends the current worker's assigned
feature files. Other supported Cucumber CLI options are preserved. Worker
processes retain the Datadog CI preload for Test Optimization instrumentation.
Because DDTest plans at feature-file granularity, scenario line selectors and
rerun files narrow discovery but are not retained as scenario-level selectors
during worker execution. Use Cucumber tag or name filters when that scenario
scope must remain active in every worker.

## Mocha Discovery And Instrumentation

DDTest supports Mocha 8 and newer. It uses Mocha's own option loader and file
collector, so discovery honors `.mocharc.*`, the `mocha` property in
`package.json`, `MOCHA_OPTIONS` on versions that support it, `spec`,
`extension`, `recursive`, `ignore`, and `sort` without loading test modules or
running hooks. Files configured with `--file` are treated as shared setup and
are loaded by every worker rather than being partitioned.

Mocha normally adds positional files to configured `spec` patterns. During a
DDTest run, the adapter replaces that merged list with the worker's assigned
files while preserving the rest of the effective Mocha configuration. This
prevents every worker from running the entire configured suite.

DDTest uses the local `node_modules/.bin/mocha` when present and otherwise
expects Mocha to be resolvable from the current project. Discovery removes
the Datadog CI preload from `NODE_OPTIONS`; test runs retain it for Test
Optimization instrumentation.

## Vitest Integration

DDTest launches its own Node adapter using the project's installed `vitest/node`
API. Install Vitest **1.6 or higher**, `dd-trace` **5.125.0 or higher**, and any
configured coverage or environment packages before running DDTest. Run from the
project directory where Node can resolve those packages. DDTest does not install
Vitest through `npx`.

Both planning and execution load the normal Vitest/Vite configuration. To use a
non-default file, pass the same `--vitest-config` value to both commands:

```bash
ddtest plan --platform javascript --framework vitest --vitest-config vitest.ci.config.ts
ddtest run --platform javascript --framework vitest --vitest-config vitest.ci.config.ts
```

Alternatively, set
`DD_TEST_OPTIMIZATION_RUNNER_VITEST_CONFIG=vitest.ci.config.ts` for both steps.
Paths are relative to the working directory. The option selects a config file;
it does not change the working directory.

Vitest owns configuration, project discovery, setup/teardown, reporters, and
coverage. DDTest runs once with `run: true` and `watch: false`, and executes only
the discovered project/pool specifications whose canonical file paths belong to
the worker's assignment. The same file can still run in multiple configured
projects. Vitest 3–5 use the public specification API; Vitest 1.6–2 use a separate
legacy adapter. Configuration and discovery errors fail the operation rather
than falling back to a filesystem glob.

### Migrating from a Vitest command wrapper

`--command` and `DD_TEST_OPTIMIZATION_RUNNER_COMMAND` are rejected for Vitest,
including direct `vitest`, `node .../vitest.mjs`, `npx`, `pnpm`, and npm-script
invocations. Remove the command override and move Vitest options to its config:

| Previous command option | Configuration or replacement |
| --- | --- |
| `--config vitest.ci.config.ts` | DDTest's `--vitest-config vitest.ci.config.ts` |
| `--project 'unit*'` | `test.project: ['unit*']` |
| `--testNamePattern smoke` | `test.testNamePattern: 'smoke'` |
| `--reporter json --outputFile results.json` | `test.reporters: ['json']`, `test.outputFile: 'results.json'` |
| `--coverage` | `test.coverage.enabled: true` plus an installed coverage provider |
| `--passWithNoTests` | `test.passWithNoTests: true` |
| Test-file arguments | Positional selections to `ddtest plan`, then `ddtest run` |

For example, replace `--command 'pnpm exec vitest run --config
vitest.ci.config.ts --project unit*'` with `--vitest-config vitest.ci.config.ts`
and add `project: ['unit*']` under that file's `test` configuration. Regenerate
any saved plan after changing the configuration or selection.

Shell setup and npm lifecycle scripts are not executed by the adapter. Run
preparation steps before DDTest, and export required environment variables to
DDTest. Keep Node flags and project loaders in `NODE_OPTIONS`; DDTest preserves
them. For Yarn Plug'n'Play, make its loaders available to Node in that environment.
Choose the Node version on `PATH` before starting DDTest.

Use Vitest directly for watch mode, UI, benchmarks, report merging, and other
CLI-only workflows. For snapshot updates, run Vitest with `--update`, or
explicitly enable `test.update` in a dedicated config. Missing snapshots in CI
still fail by default. Prefer DDTest's worker/CI-node settings for splitting;
a configured Vitest `test.shard` additionally shards each assigned batch.

### Tracing

DDTest adds the Datadog CI require and register import to worker `NODE_OPTIONS`.
It preserves an existing Datadog register import; otherwise it uses
`DD_TRACE_ESM_IMPORT`, the `register.js` next to an external tracer's `ci`
directory, or the project-local `dd-trace/register.js`, in that order.
The GitHub action exports the paths, so manually setting Datadog `NODE_OPTIONS`
is unnecessary. The tracer's require follows existing project loaders.
Discovery removes both Datadog options to avoid instrumenting file listing.
The adapter itself is a directly executed script, not a `NODE_OPTIONS` preload.

## Cypress Discovery And Instrumentation

DDTest supports Cypress 12 and newer. During planning it runs Cypress with a
temporary config wrapper and a guaranteed-missing `--spec` value. Cypress loads
the project's real JavaScript, TypeScript, ESM, or CommonJS config, applies CLI
and environment overrides, and runs `setupNodeEvents`; the wrapper reports the
resolved `projectRoot`, testing type, `specPattern`, and `excludeSpecPattern`.
DDTest then discovers matching files without opening a browser or executing a
spec. For component testing it also excludes specs matched by the E2E pattern,
matching Cypress's own behavior.

DDTest uses this command priority:

1. `--command` when set; it must invoke Cypress directly.
2. The local executable `node_modules/.bin/cypress` when present.
3. `npx cypress`.

During execution DDTest invokes `cypress run --spec` with the files assigned to
the worker. Cypress Test Optimization instrumentation must already be configured
in the project's Cypress plugin and support files as documented by `dd-trace`.
Discovery removes the Datadog CI preload from `NODE_OPTIONS`; test runs retain the
configured platform environment.

## Playwright Discovery And Instrumentation

DDTest supports Playwright 1.18 and newer. During planning it invokes
`playwright test --list` with a temporary custom reporter. Playwright itself
loads the effective configuration and collects tests, so discovery honors
`testDir`, string and regular-expression `testMatch` and `testIgnore` values,
projects, project dependencies, grep filters, `.only`, positional filters, and
other supported selection options. The reporter returns source file paths;
DDTest deduplicates files that occur in multiple projects and leaves dependency
and teardown projects out of the partition because Playwright runs that shared
lifecycle automatically with each selected primary project. Discovery never
launches a browser or executes a test.

DDTest uses this command priority:

1. `--command` when set; it must invoke `playwright test` directly.
2. The local executable `node_modules/.bin/playwright` when present.
3. `npx playwright`.

During execution DDTest passes exact file-path regular expressions for the
files assigned to each worker. It removes original positional filters so they
cannot add unassigned files. It also removes Playwright's `--shard` because
DDTest owns the file partition, and removes interactive `--ui` options. Other
options, including `--config`, `--project`, `--grep`, reporters, retries, and
workers, are retained. When `--tests-location` or
`--tests-exclude-pattern` is set, DDTest applies that additional filter to the
native file list.

Playwright Test Optimization instrumentation is provided by `dd-trace` through
`NODE_OPTIONS`, as with other JavaScript frameworks. Discovery temporarily
removes the Datadog CI preload so listing is not reported as a test session; test
runs retain it. Check the `dd-trace` compatibility range for the Playwright
version in the project; current `dd-trace` 6 releases require Playwright 1.38
or newer.

## Parallelism Selection

DDTest chooses parallelism by estimating the runnable duration of each test file,
then trying counts between `--min-parallelism` and `--max-parallelism`. In
CI-node mode, the selected count is the number of CI nodes. On a single CI node,
the selected count is the number of workers.

Duration estimates come from Datadog test suite p50 timings when available and
fall back to local discovery weights otherwise. Each candidate count is scored
as expected slowest-worker time plus the count multiplied by
`--ci-job-overhead`. Increase `--ci-job-overhead` to use fewer CI nodes, or
decrease it to prefer faster wall time. Use duration values such as `25s`, `1m`,
or `1500ms`; set `0s` to disable this overhead bias. When scores tie, DDTest
prefers fewer CI nodes or workers, then lower wall time, then lower imbalance
between workers.

Set `--target-time` to make DDTest first choose among splits whose expected
wall time is at or below that target. Use the same duration format, such as
`10m`, `300s`, or `1500ms`; the default `0s` disables the target. If no split
within `--min-parallelism` and `--max-parallelism` can meet the target, DDTest
logs a warning and selects the split with the lowest expected wall time,
ignoring CI job overhead, to get as close as possible to the target.


## Testdrive configuration checks

Before running a Jest suite, use `ddtest testdrive --framework jest --check-only --yes`.
Jest must already be installed and resolvable through the project, including Yarn
Plug'n'Play workspace packages using an ancestor loader. Nested package checks
remain incomplete when checkout-level workflows have not been validated. This mode loads configuration, reads registry/runtime metadata and
writes `.testoptimization/testdrive.json`. It installs no tracer, runs no tests
and edits no workflows. Unapplied prerequisites and unresolved CI environments
make the checks incomplete. Run from the package directory; use `--command` only
after reviewing required setup.

`--tracer-version` selects a fallback only: an existing project tracer takes
precedence. Without it, testdrive falls back to the release that every
instrumented CI job pins, and to the latest release when CI selections differ. npm metadata uses the customer's configured registry, proxy and auth.
Runtime selectors and version files resolve to a timestamped exact release from
Node metadata. CI may use a different cached patch when setup-node does not set
`check-latest`; static checks do not prove which binary ran in CI.

Exit 0 and `checks_passed: true` certify configuration checks only. The versioned
JSON contains `schema_version: 1`, `compatibility.status: "not exercised"`, feature
statuses of `"not exercised"`, and `ci_execution.status: "not exercised"`. It omits
execution-only success and run fields. Full testdrive is still required to check
behavior and telemetry; neither local mode proves real Datadog backend processing.
Other frameworks do not support check-only in this step. These flags have no
environment-variable binding.

For Jest, full testdrive compares native results without and with instrumentation, then checks advanced features with temporary tests under the original configuration. Matching existing failures do not alone fail compatibility. It writes compact JSON and an HTML report; local checks do not execute CI or prove backend processing.

Jest compatibility uses two execution pairs when the first pair differs. A recurring difference remains a suspected regression even if another test varies. Two pairs cannot rule out coincidental or repeatable flakiness; investigate the recorded differences before attributing their cause. Reporting counts include the primary instrumented suite once; repeated comparisons and synthetic probes have separate roles. Probes isolate customer selection, coverage thresholds and native retry settings while retaining the original configuration.

Frameworks without a controlled adapter retain their ordinary feature-enabled telemetry check and captured diagnostics under `.testoptimization/testdrive/`. Their stable HTML/JSON reports identify the result as telemetry-only; a passing exit does not certify behavioral compatibility or advanced features.

## Validate all discovered Jest configurations

Use `ddtest testdrive --framework jest --all --yes` to validate every discovered Jest CI configuration. Known build prerequisites run in disposable copies. Use `--all --check-only` to inspect configurations without builds or tests. `--command` selects one command, without validating unrelated CI configurations. Both modes retain one HTML/JSON report pair. A run of one command after an `--all` run never replaces the `--all` report, which `--report` reads and which alone certifies onboarding: it writes `.testoptimization/testdrive-command.json` and `report-command.html` beside it, names the kept report in `kept_report` and in its final response, and replaces only its own earlier focused report when rerun. Another `--all` run replaces the `--all` report, and without a saved `--all` report a focused run replaces the saved report as before.


### Configuration execution and preparation

A full controlled Jest testdrive exits 0 exactly when its JSON `success` is true;
failed or incomplete validation exits 1. Usage errors, such as invalid flags or
`--all` with `--command`, also exit 1. Build-tool exit codes remain in each
preparation result. Check-only exits 0 for `checks_passed: true`, without claiming
execution success. A focused `--command` pass certifies that command; the repository
summary can remain INCOMPLETE for other configurations. Default execution and
`--all` additionally require the discovered scope to be complete.

Matching default/focused commands use a single unambiguous CI environment.
Conflicting environments stay visible in `environment_differences`; use `--all`
to validate them independently. Commands keep package-local dependencies and
explicit Node executables. An arbitrary executable path still leaves static CI
runtime compatibility unverified when its version cannot be inferred safely.

Preparation runs customer code. Bundlers marked for review, package build lifecycle
scripts and dependency changes require `--allow-reviewed-builds`; they may use the
network. Rollup and webpack always load customer configuration; `tsup` and `unbuild`
need review only when a config file, package.json settings or `--config` exists. The
review request names what was found and when the agent must ask the user first. A CI build step is replayed only when the tests can reach its outputs: when its tool and output directories are known and no repository source, test-runner configuration or self-import reaches them, the build is listed for review as not replayed instead. Missing tools are reported as `tool_not_installed`. Literal substitutions
are applied by Go rather than system sed; regex/backreference patches require
review. `--timeout` defaults to ten minutes per subprocess and kills its ordinary
process group on expiry. The limit also applies to each full-suite run, baseline
and reporting-only alike, so raise it for suites that take longer; the error names
the command that hit the limit. Other frameworks retain their existing
execution contract until their controlled adapter is added.

Only preparation and `ddtest run` validation require a copy. The preview estimates
the logical bytes and execution checks free space before using clonefile/reflink,
with an independent byte-copy fallback. Copies preserve timestamps, dependencies and
links, and retain Git metadata for source identities. A copy with preparation steps
omits unrelated Git-ignored output/cache trees, which those steps rebuild; a copy
without them keeps Git-ignored inputs such as a locally compiled `dist/`.
PnP runtime/dependency and local environment inputs remain available. Declared
config files and patch targets cannot resolve outside the checkout. Windows
symlink creation can require Developer Mode or additional privilege.

Marked abandoned configuration copies and sessions are recovered under the
repository lock on the next invocation. On macOS and Linux the lock lives in
`/tmp`, like process-ownership storage, whatever `TMPDIR` is, so two invocations
of one checkout with different `TMPDIR` values still exclude each other.
Unmarked files and other repositories' storage are preserved. Failed full attempts replace old JSON evidence and remove
stale HTML; check-only, and an agent workflow attempt that stops before running
tests, retain one explicitly historical execution and leave its HTML unchanged.
Untracked or ignored files that a run in the checkout leaves behind are listed in
`cleanup.leftovers`. Inherited `DD_*` values that reach test commands without
coming from CI or ddtest are recorded in `ambient_datadog_environment`. CI step
settings that select tracer integrations (`DD_TRACE_DISABLED_INSTRUMENTATIONS`,
`DD_TRACE_DISABLED_PLUGINS`, `DD_TRACE_<INTEGRATION>_ENABLED`) apply to local runs;
other step `DD_*` values configure CI's intake and are replaced locally. HTML keeps every instrumented reporting snapshot, including
repeat pairs, while aggregate execution counts include each primary run once.
Configuration runs remain sequential while platform detection uses a scoped
process working directory; changing all adapters to explicit working directories
belongs to the after-stack refactor.
### pytest testdrive validation

Prepare the same Python environment and project dependencies used by CI, then run:

```bash
ddtest onboard --framework pytest
ddtest testdrive --framework pytest --command "python -m pytest" --yes
```

The selected environment needs pytest >=7.2. Testdrive reuses its installed
ddtrace >=4.11, or installs the requested `--tracer-version` in temporary storage.
It verifies which tracer the selected interpreter actually imports. Supported
direct, `uv run`, and `poetry run` commands retain their arguments, configuration,
fixtures, and matching CI environment. Prepare wrapper environments first;
`uv run` executes with `--no-sync` to preserve the selected dependencies.

Editable installations and path hooks into the original checkout cannot be
isolated and block execution. Use a separate environment with the test
dependencies and select local source through `PYTHONPATH` or pytest's
`pythonpath` setting; testdrive redirects those paths into the disposable copy.

Each configuration runs in a disposable checkout copy. Testdrive compares native
test identities, outcomes, failure signatures, and exit codes between an
uninstrumented baseline and a reporting-only run, then checks test telemetry and
source coverage. Existing failures may match successfully. Six isolated probe
controls exercise retries, early flake detection, skipping, quarantine, disabled
tests, and attempt-to-fix. Probe runs preserve project fixtures and plugins;
coverage thresholds are relaxed only for these small probes.

Use `--all --check-only` to inspect discovered configurations without running
tests, or `--all` to validate supported configurations separately. Unresolved tox
environments and CI setup remain visible as unvalidated. Local suite compatibility
does not certify unrelated CI configurations or remote Datadog processing.
Blocked tracer plugins, missing native results, and failed controls prevent a
pass. Python tracers that exclude parameterized tests from early flake detection
leave that control unvalidated when autouse fixtures parameterize the probe.

Keep `.testoptimization/testdrive.json` and `.testoptimization/report.html` for
the result. Owned copies, tracer installations, and probes are removed after the
run. Validation uses a local intake and needs no Datadog credentials. pytest
validation is standalone: `testdrive --agent` asks the user the coordinator's CI
questions before anything runs and returns the verdict with `final_response`
(see [Python on GitLab CI, CircleCI, Buildkite and Jenkins](onboarding.md#python-on-gitlab-ci-circleci-buildkite-and-jenkins)),
but it keeps no checkpoint: `--resume` and `--facts` are refused, and
`onboard --apply` returns the setup handoff instead of editing CI.

Without `--command`, pytest validates the selected environment's default local
command. A standalone command can pass independently of CI readiness: unresolved
CI setup and other unexecuted configurations are reported as advisories, and do
not certify CI. This selected-command policy also applies to explicit `--command`
runs for the other paired-validation frameworks. `--all`, `--check-only` and
coordinated onboarding retain their CI gates. Removing pytest CI matrix entries
after the first local check blocks validation; an unreadable inventory retains
the baseline and is advisory only for a standalone command.

`ddtest testdrive --report` reads saved pytest evidence without executing Python
or changing reports. It returns `historical_report` with `freshness_unverified`;
source, dependencies and runtime have not been revalidated. Rerun the original
testdrive invocation with the same command, environment and validation options
before claiming current success.

### Vitest testdrive validation

Run `ddtest testdrive --framework vitest --all --check-only --yes` to inspect
all statically discovered CI configurations without running tests or installing
a tracer. Then run `ddtest testdrive --framework vitest --all --yes` for separate
baseline/reporting comparisons and six controlled feature scenarios per
configuration. Both native CLI invocations and supported `ddtest run` commands
are recognized. Unknown setup and runner options remain unvalidated.

For a focused check, use `--command "npx vitest run --config ci.ts"` instead of
`--all`. Preserve CI's configuration and selection options. Testdrive requires
one Node project with the forks or threads pool; browser, typechecking and
multiple-project configurations are explicitly inconclusive. Known version
constraints follow dd-trace capabilities; a preflight pass alone does not prove
support. Matching pre-existing test failures are acceptable when outcomes and
telemetry agree. A failed feature scenario keeps validation incomplete.

The JSON report includes `execution_path` (`vitest-cli` or
`ddtest-run-node-api`), native counts and worker evidence. Skipping on the runner
path requires a successful backend negotiation and an empty persisted plan,
with no worker started. Keep `.testoptimization/testdrive.json` and
`.testoptimization/report.html`; raw events and temporary probes are removed.
Tests use a local mock backend. Real CI and Datadog processing are not exercised.

Vitest package-script shorthand (`pnpm vitest` or `yarn vitest` when that script
exists) must use `--all` for setup-aware discovery, or an explicitly reviewed
`exec vitest` command. Unsupported CI runner environment settings and preloads
are reported as unvalidated. Probe selection uses the installed CLI parser;
validation-owned scalar options are replaced rather than duplicated.

Vitest validation replaces customer reporters and their output destinations with
private native results, recording the replaced reporter names. It preserves
full-suite filters, shards and coverage gates. Only synthetic probes drop those
selections and relax all global/per-glob thresholds; coverage collection remains
on. Both paths always disable coverage `autoUpdate`, so validation cannot rewrite
the customer configuration. Unhandled errors participate in outcome comparison,
even when test JSON and a pre-existing failing exit code are unchanged.

Without `--command`, Vitest selects a single understood CI invocation or the
package test script. Setup that cannot safely be separated requires `--all` or
review. Only `run` and no-subcommand invocations are accepted; watch, benchmark,
list, related and typecheck modes remain explicitly unvalidated. Supported
`DD_TEST_OPTIMIZATION_RUNNER_*` settings become recorded command options on the
Node API path; saved-plan, CI-node and custom-worker modes still require review.
The runner report records the binary path/version used locally and warns about
recognized different CI release pins. It does not certify execution of that
remote binary. The controlled CI matrix exercises Vitest 3, 4 and 5; unknown
future versions still require effective configuration and live feature evidence.

### Mocha testdrive validation

`ddtest testdrive --framework mocha --all --check-only --yes` resolves the local
Mocha/tracer and reviews CI initialization and Istanbul/NYC wrappers without
running tests. Follow it with `ddtest testdrive --framework mocha --all --yes`.
The full run compares native results and telemetry for every discovered command,
then checks six controlled features. CLI and statically identified programmatic
Mocha runners retain their requires, hooks, reporters and options. Known npm
lifecycle hooks and literal sequential scripts are preserved; ambiguous setup
stays unvalidated. Focused diagnostics can use `--command 'npm test'` instead of
`--all`.

Use the project's installed NYC for per-test coverage; c8 alone is insufficient.
Do not duplicate an existing NYC wrapper. Full-suite coverage thresholds stay
intact; only synthetic probes relax thresholds and replace test selection.
Missing coverage from real application source remains incomplete even when all
feature probes pass. Native ESM requires actual Istanbul instrumentation; the
tracer's ESM loader alone does not supply coverage.

Mocha execution uses disposable copies so build, coverage and companion-tool
outputs stay outside the original checkout. Keep the JSON/HTML report pair.
Matching existing test failures are acceptable; missing results, changed
outcomes and failed feature controls are not success. Real CI and Datadog backend
processing are not exercised.

Validation preserves the original CI command; installing NYC does not add a
wrapper automatically. To introduce Istanbul coverage, install `nyc` first and
change the CI command explicitly (for example `npx --no-install nyc -- npm test`),
then validate that same command. Existing Babel/Istanbul instrumentation should
be checked before adding another wrapper. Native ESM is not covered by NYC's
require hook; feature results remain separate from this coverage limitation.
Reports show the covered-test ratio, which describes observed coverage rather
than proof that every application file was instrumented.

Probes replace file/name selection, disable native retries/watch/delay, preserve
requires/root hooks/UI/reporters, and override nyc/c8 coverage checks with
`--check-coverage=false`. Full-suite runs preserve the original coverage gates.
Watch commands are rejected; other hanging commands hit `--timeout`, which
terminates the process group. Place TMPDIR outside the checkout.

The following conservative discovery exceptions apply to Mocha only. Shared
Jest/Vitest discovery continues to require review where lifecycle semantics
cannot be represented safely; it is intentionally not relaxed by this PR.

| Rule | Reason and boundary |
| --- | --- |
| `mochify` or a repository script importing Puppeteer | Browser execution is outside Node Mocha validation; never used as proof of a Node test. |
| Browser shell wrappers containing only `set`, `echo`, `printf`, `mochify` | Inspectable metadata plus one browser runner. Unknown commands and substitutions remain unresolved. |
| Literal `$(which X)` in browser-only steps | Executable lookup metadata only; no arbitrary command substitution is accepted. |
| An opaque Node helper named `build` | Retained as an explicit package build requiring review, never inferred to be safe. |
| npm pre/post hooks and sequential `run-s`/`npm-run-all` | Preserve the actual npm lifecycle command, not a guessed runner. Wildcards/concurrent orchestration remain unresolved. Yarn lifecycle hooks still require review, including Yarn v1 hooks. |
| `npx --no-install` | An explicit local executable boundary. It does not authorize downloading an unknown tool. |

The preview lists retained lifecycle hooks and warns that any may upload or
publish, including through indirect scripts. Those hooks run in the disposable
copy for both comparisons; synthetic probes omit them while retaining the
runner's scoped environment and working directory.

### Playwright validation

Use `ddtest testdrive --framework playwright --all --check-only --yes` to list the discovered test configuration and check runtime/tracer compatibility without installing a tracer or executing tests. Install the repository dependencies and required Playwright browsers first. Configuration loading executes project JavaScript under the same process ownership supervision. The Unix supervisor uses Bash and `ps`; idle guards exit after their group empties and never load the tracer.

Run `ddtest testdrive --framework playwright --all --yes` for all discovered commands, or replace `--all` with `--command 'npm test'` for a simple package alias. Testdrive runs in a temporary checkout, preserving the Playwright configuration, browser projects and native retries. It adds the same builtin summary/native-result reporter through `PW_TEST_REPORTER` alongside the customer reporters and uses the same process supervisor in both modes, redirects artifacts, compares test identities/attempts/failures and exit codes, and checks local telemetry. Matching existing failures are acceptable. This baseline disables dd-trace but is not an unmodified shell execution. Asynchronous non-IPC children run in private process groups so browser and server descendants can be stopped even after their launcher exits. Node IPC children retain their IPC channel and receive the ownership preload even with a custom environment. Feature probes replace the actual CLI’s file, project, shard and repeat selectors after package aliases expand and disable dependency/teardown projects with `--no-deps`; the full comparison retains those original selections. Probe runs record both the launcher command and the resolved native command.

Each executed project gets separate retries, EFD, quarantine, disabled-test and attempt-to-fix controls. Playwright TIA skipping and per-test coverage are unsupported; the report records that exception without counting it as a passing check. Opaque setup, incomplete native results or unsupported detached process options keep validation incomplete, with a structured compatibility code for supervision failures. Literal leading environment assignments in `--command` use the shared command parser. Owned server/browser processes stop when validation ends or the owning connection closes; reused customer servers are preserved.

Keep `.testoptimization/report.html` and `testdrive.json`. HTML retains full test-command output; JSON retains bounded diagnostics and aggregate evidence. Actual CI and Datadog backend processing remain untested locally.

### Cypress validation

Install the repository dependencies and the required Cypress browser first. Run `ddtest testdrive --framework cypress --all --check-only --yes` to resolve the declared CI commands, runtimes and tracer metadata. Run without `--check-only` to compare native Cypress outcomes without dd-trace and with reporting-only instrumentation. Matching existing failures are acceptable. Both modes use the same native observer and process supervisor; Cloud recording and parallel grouping are disabled locally.

`--all` retains CLI/package aliases and supported `cypress-io/github-action` API options, including build/start/readiness inputs, browsers, configs, hooks and reporters. A CI step that runs `start-server-and-test`/`start-test` (or `run-p --race`) directly with package scripts replays its server startup and readiness URL or port for every run, probes included; inside a package alias the alias itself still runs. The action API uses the action's declared Node runtime; run locally with that same major and a compatible tracer. Unknown wrappers, unrecognized setup and unavailable browser/OS variants stay unvalidated. A focused `--command 'npm test'` checks only that command. Without an override, ddtest selects one unambiguous declared CI invocation, or a unique package script when CI has none. When CI has a Cypress command that cannot be resolved statically, testdrive stops and names it instead of falling back to a package script. Multiple invocations require `--command` or `--all`; no Cypress command is guessed. A successful focused command exits 0 and certifies only that selected validation; other configurations and actual CI execution remain unvalidated. Failed required checks exit nonzero. `--check-only` exits 0 when its checks pass, while execution remains incomplete (without claiming successful execution). Cypress component testing and Windows process supervision are explicitly unsupported by this testdrive; when a configuration also declares component testing, the report lists it under `not_exercised`. Probes always run with `retries=0`: they append `--config retries=0` (or set the API `config.retries`), ignore `CYPRESS_RETRIES`, and override retries returned by a customer `setupNodeEvents`. Paired comparisons include each test's native attempt history. Recording keys, `CYPRESS_RECORD_KEY` and `CYPRESS_CLOUD_TOKEN` are redacted from the terminal preview, `testdrive.json` and the HTML report.

Five controlled checks validate retries, early flake detection, quarantine, disabled tests and attempt-to-fix. **Cypress TIA skipping and application coverage validation are deferred**. They are neither passed nor unsupported by the tracer, and missing application coverage does not block those five controls. Preserve existing coverage instrumentation. Real Datadog/Cypress Cloud processing and actual CI execution are not exercised locally.

Execution uses disposable copies and removes owned browser/server processes and artifacts. Keep the report pair in `.testoptimization/`; JSON records commands, observed counts and bounded diagnostics, while HTML retains full test output. Unknown environment-printing utilities remain setup review items rather than receiving repository-specific exemptions.

### Cucumber validation

`ddtest onboard --framework cucumber` prints the Cucumber setup, including early
tracer initialization, NYC source coverage and scoped instrumentation for mixed
framework repositories. It does not edit files.

Run `ddtest testdrive --framework cucumber --all --check-only --yes` to inspect
CI commands and runtime requirements, then omit `--check-only` to validate them
in disposable copies. A focused command can use `--command 'npm test'`. The
original command runs without dd-trace and with reporting-only instrumentation;
matching existing failures are acceptable. The public message formatter supplies
native scenario results, including hooks and final retry outcomes. Incomplete
messages cannot certify compatibility.

Cucumber testdrive requires version 8 or later; the existing plan/run adapter
still supports version 7. All six controls are required. Cucumber reports coverage at suite level; the
report associates it with scenarios without claiming per-scenario precision.
Feature/config/support files alone do not prove application coverage. Native ESM
requires explicitly configured Istanbul instrumentation in addition to NYC.
Testdrive preserves declared loaders; it does not inject one merely because it
is installed, or add NYC around an existing c8 command. Unknown scripts,
dynamic variables, orchestration globs and alias-specific working-directory or
environment changes remain unvalidated with an explanation.

Feature probes and their step definitions use the same recoverable ownership
records as other adapters. On macOS and Linux, every Node process of a run,
including NYC and `cucumber-js`, uses the same process supervisor as Playwright and Cypress, so
owned processes stop when validation ends or when ddtest itself is killed. The
next run recovers any leftover session, configuration copy and ownership
storage. Only the JSON/HTML report pair remains in the customer repository.
Local checks do not exercise customer CI or Datadog processing.

A run that exceeds `--timeout` is reported as `<run> exceeded --timeout <limit>;
raise --timeout or fix the hanging step`, in that run's `timeout`, the
compatibility reason and the blocking checks, for every framework. The missing
results, coverage and feature probes it caused are not reported again.

Cucumber probes use an owned empty config, dropping customer tags/name/profile/paths
while retaining resolved support imports, World and unconditional hooks. Their step
definition is isolated from customer catch-all definitions; tagged hooks remain
checked by the actual suite. Original parallel commands stay parallel: missing
worker coverage/control telemetry remains explicitly unvalidated rather than
being hidden by a serial rerun. The selected dd-trace sends no suite coverage
from Cucumber parallel workers, so the report says so and does not advise adding
NYC. When coverage is missing, the advice follows the command's own setup: NYC
already on the command, c8, or no coverage tool.

### WebdriverIO validation

Install project dependencies and the browsers/drivers required by the original
WDIO configuration. `ddtest onboard --framework webdriverio` prints scoped CI
setup instructions without editing files. The action installs tracing in CI;
local testdrive uses an existing tracer or a temporary installation.

Run `ddtest testdrive --framework webdriverio --all --check-only --yes` to inspect
the inventory, then `ddtest testdrive --framework webdriverio --command 'npm test'
--yes` for one actual local-runner command. An explicit `--all` executes every
discovered configuration; inventory alone is not permission to start the matrix.
Both comparison modes preserve configuration, services, hooks, reporters and
capabilities, with the same native observer and process supervisor. Baseline
tracing is disabled; matching existing failures are acceptable. Missing native
worker results or incomplete telemetry keep validation incomplete.

Each selected capability needs retries, EFD, quarantine, disabled-test and
attempt-to-fix controls. TIA skipping and code coverage are unsupported and are
never counted as passed. With Jasmine on jasmine-core 5, dd-trace does not apply
retries, EFD, disabled-test or attempt-to-fix controls; those report a `known
limitation` (never passed) and upgrading to WebdriverIO 10 (jasmine-core 6) enables
them. A control the tracer reported without applying is `tracer_control_not_applied`;
report such blockers rather than changing the suite. Browser runners, custom adapters and standalone browser
automation remain outside this validation. Unknown wrappers and dynamic script
orchestration stay visible for review. Preserve unrelated servers; an occupied
static-server port blocks execution until local setup is resolved.

A focused pass certifies only that command; unexecuted variants can leave overall
onboarding incomplete. Finish CI edits before the final full run and report both
verdicts. Only `.testoptimization/report.html` and `testdrive.json` remain. HTML
contains full test output; JSON bounds diagnostics. Actual customer CI and Datadog
backend processing are not exercised locally.

### Coordinated execution for coding agents

Use `ddtest testdrive --framework <name> --all --agent --yes` for an existing
JavaScript setup. Follow its structured next action, then `testdrive --report`
for a fresh final response. `--report --detail plan` inspects resolved commands
without running them. `onboard --apply --yes` adds recognized setup first. See
[agent coordination](onboarding.md#agent-coordination-and-fresh-results) for
bounded resume, setup facts, services, exclusions and freshness guarantees.

## Select CI test commands

`ddtest select` decides whether a CI test command can skip.
Run it from the repository root in an environment that contains pytest, its plugins, project dependencies, and ddtrace with discovery support.
Configure Datadog credentials as for normal planning.

```sh
ddtest select --output selection.json
```

This mode currently supports Python with pytest.
It detects the platform and framework, collects the actual command, and requests TIA decisions at the command's test level.
Collection imports project modules and runs collection hooks, but it does not execute test bodies.
Pytest receives the original arguments, configuration, and inherited options.

Use the existing command override to select another invocation:

```sh
ddtest select --command '.venv/bin/python -m pytest --maxfail=1 tests/unit' \
  --output selection.json
```

Runtime configuration uses the selected Python interpreter or explicit `--runtime-tags`.
Runtime tags come from the Python the command runs: the interpreter itself, `uv run` with its environment options or `poetry run`, or the environment of a pytest entry point such as `.venv/bin/pytest` or the `pytest` found on `PATH`.
For other launchers, and for `uv run` options that can select another environment, such as `--with`, provide complete runtime tags.
With `--runtime-tags`, a command whose Python is known is still probed; a different major or minor version keeps the command runnable.
Collection records as `unskippable_files` the files of the collected tests that the SDK's discovery reports as unskippable.
For pytest, ddtrace reports a test as unskippable when it carries `skipif(False, reason="datadog_itr_unskippable")` once every collection hook has run, so markers that a `conftest.py` hook adds count, and a file that only mentions the reason doesn't.
When the discovery doesn't say for every test whether it is unskippable, as with a ddtrace that predates this report and with the other frameworks, collection runs the source checks instead: a file is unskippable when it, or a `conftest.py` above it, contains the reason.
The decision reads that list instead of reading the files again.

The structured result includes the checkout identity, original command, collected tests, candidate source files, and execution configuration.
It records a decision and reason for each command and job.
The test level is the one the command's ddtrace skips at: `suite` when `_DD_CIVISIBILITY_ITR_SUITE_MODE` is true or unset, and `test` when it is false.
`--test-skipping-mode suite` or `--test-skipping-mode test` sets it explicitly; it must match the level the job's ddtrace runs at.
The inventory records it as `datadog.test_level`, and each command records it as `test_level` in the selection.
The selection's `test_level` is the level of all its commands, or `mixed` when they differ.
Commands at different levels each ask Datadog at their own level.

At suite level, a file stays runnable while one of its suites is not skippable.
At test level, Datadog's skippable tests are matched one by one by module, suite, name and parameters, and a file stays runnable while one of its tests is not skippable.
A command can skip only when no file is left to run.
A command that runs, runs unchanged: at test level, ddtrace skips its remaining skippable tests as it runs.
Discovery failures, empty inventories, incomplete identities, and disabled skipping keep the command runnable.
So does a Datadog that doesn't answer the settings, skippable tests or test management request; the reason then starts with `suite planning unavailable: no answer from Datadog:` (or `test planning` at test level) and names the failed requests, where an answer that keeps files runnable gives `runnable suites`.
With `--strict-discovery`, collection failures stop planning without replacing an existing selection file.
Unskippable markers and Attempt to Fix tests also require execution.

`select` accepts the root flags `--platform`, `--framework`, `--command`, `--test-skipping-mode`, `--strict-discovery`, and `--runtime-tags`.
The other root flags configure `plan` and `run`, and `select` rejects them.

Full collection requires the test environment during selection.
The selected jobs can avoid test execution, but selection does not promise to avoid dependency setup.
Existing saved worker plans and response caches remain unchanged.
`ddtest plan` discovers tests as before, unless it plans from an inventory; see [Planning from inventories](#planning-from-inventories).

### Commands from the caller

By default `select` and `collect` take one test command, from `--command` or the framework's default. A pipeline
generator or an orchestrator already knows every CI job's commands and the environment each runs in. It can list
them in a commands file instead:

```json
{
  "schema_version": 1,
  "commands": [
    {"id": "unit-py312", "job": "test (ubuntu-latest, 3.12)", "env_hash": "py312",
     "argv": [".venv/bin/python", "-m", "pytest", "tests/unit"], "cwd": ".",
     "env": {"DD_ENV": "ci", "PYTHONHASHSEED": "0"}},
    {"id": "integration-py312", "job": "integration (3.12)",
     "argv": [".venv/bin/python", "-m", "pytest", "tests/integration"]}
  ]
}
```

```sh
# collect and decide in one place
ddtest select --commands commands.json --output selection.json

# or collect each command into its own inventory, and decide elsewhere
ddtest collect --commands commands.json --output-dir inventories
ddtest select --inventory inventories/unit-py312.json.gz --inventory inventories/integration-py312.json.gz --output selection.json
```

A command uses the field names of an inventory's identity, so a commands file is the inventories before collection:

- `id` names the command in the selection, and its inventory file, `<id>.json.gz`. It is letters, digits, `.`, `_`
  and `-`, and is unique in the file, ignoring case.
- `job` is the CI job the command belongs to. Commands with the same `job` are that job's commands, and the job
  skips only when all of them can.
- `env_hash` is the job's environment hash, as `collect --env-hash` takes it. Optional.
- `argv` is the command, unchanged; `cwd` is where it runs, `.` by default. Collection supports commands that run at
  the repository root; any other `cwd` keeps the command at `run`.
- `env` holds the variables the job sets for the command, on top of ddtest's own environment. Collection, its
  runtime and package probes, the identity Datadog is asked about and the inventory's environment hashes all see
  them, as the job would run the command. Runtime tags a command's `env` declares, such as
  `DD_TEST_OPTIMIZATION_RUNNER_RUNTIME_TAGS`, are checked against the interpreter that collects, as `--runtime-tags`
  are; `--runtime-tags` wins over them. `env` may not set `DD_API_KEY`, `DD_APP_KEY` or `DD_GIT_*`, in any case: collection never
  passes Datadog keys to repository code, and git values come from the checkout.
- `interpreter` is the interpreter the command runs, when `argv` doesn't name it. Optional. See below.

#### Commands that run pytest through a test runner

Some repositories' CI jobs call the repository's own test runner, which prepares an environment and runs pytest
inside it. List such a command as the job runs it, and name the interpreter it runs with `interpreter`:

```json
{"id": "vendor-py312", "job": "vendor 3.12",
 "argv": ["scripts/run-tests", "--venv", "f4cf61b462bb"],
 "interpreter": ".cache/test-environments/f4cf61b462bb/bin/python"}
```

Collection runs `argv` unchanged, as it runs any command, so the runner prepares its environment as it does for the
job. pytest collects there, as long as the runner passes ddtest's variables through to it. Collection then probes
`interpreter` for the runtime and packages that the inventory records, so the interpreter may be one that the runner
creates. A command that doesn't run pytest itself and names no `interpreter` stays at `run`.

A command that names its `interpreter` can read files that ddtest doesn't know about, such as a runner's suite definitions,
so its inventory decides only for its own commit: `select --inventory` for another commit keeps it at `run`.
Collection records one pytest run per command: ddtrace's discovery report keeps only the last run of a command that
runs pytest more than once, so list one command per pytest run.

With `--commands`, `select` and `collect` take no `--command` or test patterns, and `collect` takes `--output-dir`
instead of `--output`, `--job` and `--env-hash`. `collect --commands` prints a JSON list of the inventories it wrote,
with each command's `id`, `job`, `file` and `keys`; it writes none when a command fails with `--strict-discovery`.
`fingerprint --commands` takes no `--job` or `--env-hash` either, and prints the same list without each `file`.
`--runtime-tags`, `--lock-file` and `--image` apply to every listed command.

### Collect in one place, select in another

Collection needs the test environment; the decision needs Datadog credentials.
To keep credentials out of the test environment, split the two:

```sh
# in the test environment, at the repository root
ddtest collect --job unit --command '.venv/bin/python -m pytest tests/unit' --output inventory.json.gz

# where the credentials are; no checkout, test files or Python needed
ddtest select --inventory inventory.json.gz --output selection.json
```

`ddtest collect` accepts the same root flags as `select` and collects exactly as `select` does.
It writes one inventory per command and environment, as gzipped JSON, and prints the inventory's keys:

```json
{"environment": "4f0c…", "exact": "9a1e…"}
```

The file is written to a temporary name and renamed when complete, so it is either complete or absent, and a failed collection leaves an existing file in place.
With a ddtrace whose discovery also writes a collection summary, `collect` reads it whatever the command's exit status.
When files fail to collect, ddtrace exits with an error, or with `0` under `--continue-on-collection-errors`, and its summary names each file with pytest's message.
Their names go to `collection_errors`, the tests of the other files stay in the inventory, and the inventory stays incomplete, so `select` runs the command, and `--strict-discovery` still fails.
Any other failure keeps no tests, as before, and so does a failure with a ddtrace that writes no summary.
`collect` also copies the files pytest collected from to `collected_files`, and the tests that are skipped whatever runs to `static_skips`, both of which ddtrace's discovery leaves out of `tests`; `select` doesn't read either, and the three fields stay out of the keys and the digest.
`collect` turns off the instrumentation telemetry of the command it collects.
With `DD_API_KEY` set, `collect` uploads the checkout's git metadata to Datadog while it collects, as `plan` does; this is the only request it sends, and a failed upload is a warning.
The upload reads the key before collection starts, and `collect` removes `DD_API_KEY` from the environment of every command it runs, so repository code never sees the key.
Without `DD_API_KEY`, `collect` sends nothing to Datadog; the commit's git metadata must then reach Datadog from the checkout in another way, for example `datadog-ci git-metadata upload`.

`collect` takes these flags besides the root flags:

- `--output`: the inventory file.
- `--job`: the CI job the command belongs to, such as `test (ubuntu-latest, 3.12)`. Without it, the job is named after the framework. Collect each command of a job with the same `--job`.
- `--env-hash`: the job's environment hash, such as the one a test matrix runner computes. Empty without it.
- `--lock-file`: a lock file the job installs from, inside the repository; repeat it for several. It is recorded relative to the repository root, as changed-file lists name it. Without it, collect hashes the lock files it finds at the repository root: `uv.lock`, `poetry.lock`, `pdm.lock`, `Pipfile.lock` and `requirements*.txt`.
- `--image`: the digest of the image the job runs in. Without it, collect reads `CI_JOB_IMAGE`.

#### The inventory

| Field | Contents |
| --- | --- |
| `schema_version` | `1`. A reader treats another version as no inventory. |
| `identity` | `repo` (host and path, such as `github.com/acme/widgets`), `commit`, `job`, `env_hash`, the unchanged `argv`, `cwd`, and `pytest_config`: the file pytest reads for the command, also when `PYTEST_ADDOPTS` names it, and the sha256 of its bytes. |
| `inputs` | `lock_files` and `lock_sha256` (`none` without a lock file); `venv_sha256`, the sha256 of the sorted `name==version` list of the distributions installed once the command ran; `image`; `configurations`, the runtime values ddtrace reports; `plugins`, pytest and the distributions that register pytest plugins, with their versions; `env`, every variable of the collection environment as its name and `sha256:` of its value; `env_excluded`; `env_set_by_producer`. |
| `producer` | The ddtest that wrote the file, its version and when. |
| `datadog` | What select sends Datadog: the framework, the service, environment and test level the workers report, the raw values of the variables that change Datadog's answer, and the checkout's git values. |
| `keys` | `environment` and `exact`, described below. |
| `complete`, `errors` | Whether collection succeeded, and why not. |
| `tests` | The collected tests, as ddtrace's test discovery reports them. |
| `unskippable_files` | The test files with a test the discovery reports as unskippable, or, without that report, the files that carry an unskippable marker or whose `conftest.py` files do. |
| `counts`, `cases_sha256` | The number of test files and tests, and the sha256 of the canonical JSON of `tests` and `unskippable_files`. |
| `collection_errors` | Only when files failed to collect: each file, relative to the repository root, and pytest's message. `tests` then holds the tests of the files that collected, and `complete` stays `false`, so `select` runs the command. |
| `collected_files` | Every file pytest collected at least one test from, relative to the repository root and sorted, including files whose tests are all skipped or deselected, which `tests` leaves out. Absent when ddtrace wrote no collection summary. |
| `static_skips` | The tests ddtrace's discovery leaves out of `tests` because a `skip` marker, or a `skipif` whose condition isn't a string and is true, skips them whatever runs, in the records of `tests`. Absent when ddtrace wrote no collection summary. |

`env` leaves out two kinds of variables:

- Variables that change on every run or commit of the same job are listed in `env_excluded`, so reruns and later commits share the environment key: run, job and pipeline IDs, numbers and URLs (`GITHUB_RUN_ID`, `CI_JOB_ID`, `BUILDKITE_BUILD_ID`), the files a runner creates for each step (`GITHUB_ENV`, `GITHUB_OUTPUT`), and the commit's SHA, message and author (`GITHUB_SHA`, `CI_COMMIT_SHA`, `DD_GIT_COMMIT_SHA`). A change to one of them doesn't change the key, even when the collected command reads it.
- Secrets, recognized by names such as `*_TOKEN`, `*_KEY`, `*SECRET*` or `*PASSWORD*`, are never recorded, not even hashed. They are listed in `env_set_by_producer` with the variables collection sets for the command, such as `PYTEST_ADDOPTS`. A variable that collection sets and the environment also sets keeps its hashed value, since collection adds to it.

Only the variables that change Datadog's answer reach the file with their values, in `datadog`: `DD_SERVICE`, `DD_ENV`, `_CI_DD_ENV`, `DD_TAGS`, `_CI_DD_TAGS`, `DD_TEST_OPTIMIZATION_RUNNER_RUNTIME_TAGS`, `DD_TEST_OPTIMIZATION_RUNTIME_TAGS`, `DD_CIVISIBILITY_ITR_ENABLED`, `_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING`, `_DD_CIVISIBILITY_ITR_SUITE_MODE`, and `DD_TEST_MANAGEMENT_ENABLED`.

#### Keys and reuse

Both keys are sha256 over canonical JSON (RFC 8785):

- The environment key covers `identity` without the commit, and all of `inputs`. It matches for the same command in the same environment on any commit, so an inventory of an earlier commit can be reused.
- The exact key is the environment key plus the commit. It matches only the inventory of that commit.

Store inventories by their keys and give `select` the inventories of the jobs to decide: the inventory of the selected commit when there is one, otherwise the latest inventory with the job's environment key. `select` applies these rules:

- It decides for `DD_GIT_COMMIT_SHA` when set, otherwise for the one commit the inventories name. Inventories of several commits without `DD_GIT_COMMIT_SHA` are an error.
- Datadog is always asked about the selected commit, also for an inventory of an earlier commit. For such an inventory, select sends the selected commit with the select process's `DD_GIT_BRANCH`, `DD_GIT_TAG`, `DD_GIT_COMMIT_MESSAGE`, `DD_GIT_COMMIT_HEAD_SHA` and `DD_GIT_COMMIT_HEAD_MESSAGE`, keeping the inventory's branch when `DD_GIT_BRANCH` isn't set.
- A complete inventory whose keys and test digest match its contents can skip, as Datadog's answer allows.
- An inventory of an earlier commit lists the tests of that commit. Tests added since are not in it. With `--changed-files`, select reads the paths changed between the inventories' commits and the selected commit, one per line, as `git diff --name-only --no-renames <inventory commit> <selected commit>` writes them. Pass `--no-renames`, so a renamed file is listed under its old name too; `-z` output and git's quoted paths are read as well. An earlier commit's inventory then can't skip when a changed path can change what its command collects: a test file by pytest's default names (`test_*.py`, `*_test.py`), a `conftest.py` or `__init__.py`, a pytest configuration file, or the inventory's own configuration or lock files. When the inventory has doctests in files those names don't find, such as modules whose doctests `--doctest-modules` collects or text files `--doctest-glob` names, a changed file with the extension of one of them counts too: an edited module can gain doctests, a new file can have its own, and the list doesn't tell an added file from an edited one. Select tells a doctest by the name pytest gives it, after the object it documents or the text file. Files a custom `python_files` pattern names don't widen the paths that count. Without `--changed-files`, select trusts Datadog's answer for the inventory's tests, and new test files are not seen. When several inventories of different earlier commits are reused, list the changes since the oldest of them.
- A job with no inventory gets no decision; run every job without a decision.
- When a changed path keeps an earlier commit's inventory from skipping, the command and its job record `"inventory": "stale"` in the selection, next to the reason. The inventory's keys still match, since the changed files are outside them, but its tests are out of date. Other reasons to run, and skipped commands, leave the field out.

`ddtest fingerprint` prints the keys that `collect` prints for the same command and environment, without collecting:

```sh
ddtest fingerprint --job unit --command '.venv/bin/python -m pytest tests/unit'
```

```json
{"environment": "4f0c…", "exact": "9a1e…"}
```

It computes the inventory's `identity` and `inputs` as `collect` does: it reads the pytest configuration and lock files and runs the runtime and packages probes, but it doesn't run the command, so it takes seconds. It takes the flags of `collect` except `--output` and `--output-dir`, and the same root flags. With `--commands`, it prints one entry per command, with its `id`, `job` and `keys`, as `collect --commands` does without the `file`. It writes no file, uploads no git metadata, sends nothing to Datadog and needs no API key; like `collect`, it removes `DD_API_KEY` from the environment of the probes. Give it the job's options and environment, as for `collect`: a different `--job`, `--lock-file` or variable gives another key.

`fingerprint` fails, and prints no keys, where its keys could differ from the ones `collect` would print:

- A probe fails, for example because the command's Python is missing, or `--runtime-tags` are incomplete, or the inventory `collect` writes would be incomplete for another reason, such as a `cwd` other than the repository root.
- The command runs Python through `uv run`, which installs the project's environment as it starts, and that environment is out of date. `collect` lists the packages after the command ran, so `fingerprint` checks with `uv sync --check --inexact` and the command's uv options, which changes nothing, and fails with uv's message when the check fails. Run `uv sync`, or the job's own setup, before `fingerprint`. Commands with `--no-sync`, with `UV_NO_SYNC` set or without a `pyproject.toml` are not checked, since `uv run` doesn't install anything for them.

On each change, the keys and the stale field keep inventories up to date, and each job's tests are discovered at most once:

1. Run `select --inventory --changed-files` with each job's latest inventory.
2. Run only the jobs it doesn't skip.
3. Each job that runs installs its environment, then runs `fingerprint` and looks up the environment key among the stored inventories.
4. When no stored inventory has the key, the job runs `collect` and stores the result as its latest inventory. Otherwise it fetches the stored inventory.
5. The job runs `plan --inventory` with that inventory, which splits its tests without discovering them again. When the selection marked the inventory stale, it adds `--changed-files` with the paths changed since the inventory's commit. If the plan fails with `plan_inventory_stale`, the job runs `collect`, stores the result as its latest inventory, and plans again from it.
6. Each CI node runs `ddtest run --ci-node <N>` as after any plan.
7. When a stale inventory was planned, the job runs `collect` beside its tests, in another step or job with the same environment, and stores the result as its latest inventory, so the next change starts from it. The collection is off the tests' path. If it fails, the old inventory stays, and the next change lists the paths changed since its commit.

#### Selecting from inventories

`ddtest select --inventory` decides as `select` with live collection would have, and writes the same selection file.
It takes no collection flags or test patterns; `--changed-files` is its only other flag.
Repeat `--inventory` for every command of every job; inventories with the same `identity.job` are that job's commands, and the job skips only when all of them do.
Datadog is asked about the inventory's repository, commit and worker identity, not the select process's:

- `DD_SERVICE`, `DD_ENV`, `DD_TAGS` and `DD_TEST_MANAGEMENT_ENABLED` of the select process are ignored, with a notice; the inventory's values apply, or the defaults where the inventory has none.
- `DD_CIVISIBILITY_ITR_ENABLED=false` and `_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING=true` apply and keep every command runnable. The select process can turn skipping off, never on.
- When `DD_GIT_REPOSITORY_URL` is set and differs from the inventories, select fails. Credentials in the URL are removed before the comparison.
- Paths come from the inventory, relative to the collected repository's root, wherever select runs.
- Run in a git repository whose `HEAD` is the selected commit, with `DD_API_KEY` set, select uploads that commit's git metadata from it once, and waits for the upload, up to a minute, before any command asks Datadog. Elsewhere, or without a key, it uploads nothing, and Datadog gets the commit's git metadata from `collect` with `DD_API_KEY`, or from another upload from a checkout. As for `collect`, the upload's git commands run without `DD_API_KEY`, and select runs no repository code.

An inventory is untrusted input, since repository code produced it.
A command stays runnable when its inventory is incomplete, records collection errors, lacks its identity or unskippable files, or has keys, counts or a test digest that don't match its contents; a field the keys cover that this ddtest doesn't know is such a mismatch.
An inventory of a schema version this ddtest doesn't know can't be decided from: its job runs, whatever its other commands decide. When such an inventory doesn't even name its `identity.job`, any job may have a command select can't see, so no job gets a decision.
Select fails, and leaves an existing selection file in place, when an inventory doesn't decode, is larger than 256 MiB uncompressed, has no repository or commit, names a git repository or commit other than its identity's, names a test or unskippable file outside the repository, or when two inventories name different repositories or the same command.

#### Planning from inventories

`ddtest plan --inventory` splits a job's tests across CI nodes from the inventories `collect` wrote for the job's commands, instead of discovering them:

```sh
# in the job's checkout and environment, at the repository root
ddtest plan --inventory inventories/unit-py312.json.gz --max-parallelism 8
ddtest run --ci-node <CI_NODE_INDEX>
```

It runs no test discovery: no file scan, no pytest collection and no test command.
The tests and `unskippable_files` come from the inventories; everything else is as without `--inventory`.
`plan` still fetches settings, skippable tests and suite durations from Datadog for the checkout's commit, probes the runtime or takes `--runtime-tags`, and writes the same `.testoptimization/` files, which `ddtest run` reads as usual.
For the same tests, the plan is the one live discovery gives: the same runnable files, weights, CI node count and splits.
A job whose tests are all skippable still gets an empty plan, as without `--inventory`.

- Repeat `--inventory` for each command of the job. They must name the same `identity.job`; the plan runs each test file once, whichever commands collected it.
- The test level is the one the inventories record for the job's workers, `datadog.test_level`. At `suite` level the plan uses the inventory's test files as fast discovery would list them, and at `test` level its tests as full discovery would. `--test-skipping-mode`, when given, must match it. `ddtest run` starts the workers at the level saved in the plan, so they skip as the plan expects without a `--test-skipping-mode` of their own.
- An inventory of an earlier commit is valid. Its tests are planned with the selected commit's durations and skippable tests, so the split can be uneven, and a log line names the inventory's commit. Tests added since are not in it. Without `--changed-files`, the plan doesn't see them.
- `--changed-files` lists the paths changed between the inventories' commits and the checkout's commit, in the format `select --changed-files` reads. For an inventory of an earlier commit, the plan then reads each changed path:
  - A test file the inventory has tests in and the checkout still has runs in full: the plan never skips it, so tests added to it run too. When the file is split by test, its last part runs the tests the other parts don't name, so a new test runs once.
  - A test file the inventory has tests in and the checkout doesn't have is left out, with its tests. A test file missing from the checkout and from the list is still an error.
  - A change that can change what the command collects fails the plan with `plan_inventory_stale`, before any request to Datadog: the paths that make `select` mark an inventory stale, other than the test files the inventory already has. That is a `conftest.py` or `__init__.py`, a pytest configuration file, the inventory's own configuration or lock files, and, in the checkout, a test file by pytest's default names that the inventory has no tests in, such as a new one. When the inventory has doctests in files pytest's default names don't find, a file with their extension that the inventory has no tests in counts only when it contains a `>>>` prompt, since pytest finds no doctest without one. An inventory of a command that names its interpreter fails with any change, as `select` keeps it at `run`. Collect the job again, and plan from the new inventory.
  - Other paths change nothing.
  An inventory of the checkout's commit plans as without the flag.
- `plan --inventory` takes no test patterns, and none of the flags or settings that choose or run discovery: `--command`, `--vitest-config`, `--tests-location`, `--tests-exclude-pattern`, `--test-discovery-cache`, `--force-full-test-discovery` and `--strict-discovery`. It takes the splitting flags, such as `--min-parallelism`, `--max-parallelism`, `--ci-job-overhead` and `--target-time`.
- Same-basename Python files are kept on different CI nodes as without `--inventory`: the plan computes it from the inventory's paths.

`plan --inventory` validates the inventories as `select --inventory` does, but an inventory it can't use is an error, never a reason to discover the tests.
It fails with `plan_inventory_invalid`, and plans nothing, when an inventory doesn't decode, has an unknown schema version, is incomplete or records collection errors, has keys, counts or a test digest that don't match its contents, or lacks its unskippable files.
It also fails when the inventories collected another framework, name different jobs or test levels or the same command twice, are for another repository than the checkout, or list a test file the checkout doesn't have, and when it runs outside the repository root.
With `--changed-files`, a change only a new collection can plan fails with `plan_inventory_stale` instead.
Run `plan` without `--inventory` to discover the tests instead.
