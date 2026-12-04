# Architecture

The project has two jobs: insert the SDK's testing hooks during a native Go
build, and offer a small runtime that writes CI Visibility events. Separating
them lets us compare instrumentation with the full SDK and with Mini while
keeping the same testing entry points.

The CLI defaults to `mini`, which links this module's CI runtime without
external module imports. Explicit `--runtime=sdk` selects the exact, unreplaced
SDK version in [`internal/version`](../internal/version/version.go). The
module's `go.mod` requires nothing: the ported SDK tests assert through
[`internal/testassert`](../internal/testassert/assert.go), which imports only
the standard library, so a consumer's `go mod tidy` never gains a module from
this one.

## Build time and runtime

The CLI finishes preparing the overlay before Go starts compiling. The resulting
test binary contains the testing hooks and selected runtime; running that binary
does not need the CLI.

```mermaid
flowchart TB
    subgraph build["Build time"]
        CLI["ddtest instrument test: choose<br/>sdk or mini"] --> Plan["Resolve packages and<br/>prepare overlay"]
        Plan --> Selection{"Testify, goleak, SDK hooks,<br/>coverage, Orchestrion<br/>or link signal?"}
        Selection -->|Yes| Tools["Selective<br/>compiler/coverage<br/>wrapper"]
        Selection -->|No| Go["Native go test:<br/>compile and link"]
        Tools --> Go
    end
    Go --> Binary["Instrumented test<br/>binary"]
    subgraph execution["When the binary runs"]
        Binary --> Testing["testing entry points"]
        Testing --> Hooks["CI testing hooks and<br/>policies"]
        Hooks --> Runtime["SDK or Mini, fixed<br/>when the binary was<br/>built"]
        Runtime --> Output["CI event delivery"]
    end
```

Orchestrion is the reference instrumenter in differential tests and can also
[share a build with Mini](orchestrion.md) to instrument application code. ddto
implements only the testing hooks: its front end prepares one overlay per
invocation, and its compiler processes make only selected source edits. In
combined builds, Orchestrion owns the application instrumentation engine.

| Code | Owns |
| --- | --- |
| [`cli`](../cli/cli.go) | CLI entry point for `ddtest instrument`, runtime selection, activation and interrupt handling |
| [`internal/runner`](../internal/runner/run.go) | Go flags, package discovery, overlay merging, temporary files and child exit status |
| [`internal/instrument`](../internal/instrument/transform.go) | Validation and source edits for `testing`, Testify, goleak and SDK CI/span boundaries |
| [Extracted `gotesting`](../internal/thirdparty/dd-trace-go/civisibility/integrations/gotesting) | Test callbacks, parallel ownership, retries and CI policies |
| [`internal/minitracer`](../internal/minitracer/README.md) | Event fields, identities, byte accounting and batching |
| [`internal/cidelivery`](../internal/cidelivery/idle.go) | Test admission, idle delivery and leak-check coordination |
| [`internal/citransport`](../internal/citransport/transport.go) | Test-cycle delivery, retries, compression and request-body lifetime |
| [`propagation`](../propagation/context.go) and [`testopt`](../testopt/testopt.go) | Public context exchange and native-client API |
| [`internal/thirdparty`](../internal/thirdparty/README.md) | Maintained SDK, codec and platform subsets with source provenance |

## Preparing an overlay

An overlay maps a logical source path to a backing file. Go reads that backing
file during its build. The original files remain in their project, SDK or
toolchain directories.

```mermaid
sequenceDiagram
    participant CLI as ddto / runner
    participant Go as Go tool
    participant AST as Transformer
    participant Plan as Overlay files
    CLI->>CLI: Parse flags and apply activation default
    CLI->>Go: go list -deps for testing, runtime and client packages
    Go-->>CLI: Each package once: metadata, imports and test imports
    opt Unknown test imports, or libraries outside that graph
        CLI->>Go: go list -deps for test-only imports, otherwise -find
        Go-->>CLI: Testify, Mini goleak and SDK source and module metadata
    end
    opt Library reachable
        CLI->>AST: Validate versions and APIs
        CLI->>AST: Prepare library entry hooks
        AST-->>CLI: Source edits, hooks and content fingerprints
    end
    CLI->>AST: Effective testing sources
    AST-->>CLI: Validated source edits
    CLI->>Plan: Hooks, imports and overlay JSON
    CLI->>Go: go test -overlay=plan, with selective tools when needed
    Note over Go: Native build and cache decisions
    Go-->>CLI: Output and exit status
    CLI->>Plan: Remove files after Go exits
```

The transformer parses Go's `testing` package and applies edits at source
positions. It returns only changed files and retains logical filenames through
line directives. A generated file declares the private SDK hooks with
`go:linkname`. For Mini, when testing declares its parallel-test counter, the
file also registers the function that in-process retries use to record the end
of a parallel attempt; nothing outside testing can reach that counter. Each
selected package with tests receives a virtual test file that imports the
chosen runtime. It joins the package's internal tests when the package has no
external test package, so Go compiles and vets no additional package. An
external test package receives it instead, as does a package that the runtime
itself imports, because only an external test package may import an importer
of the package under test. With the internal placement, the runtime and its
dependencies initialize before the package under test; the generated `init`
follows the package's other files, and Mini's import name, `__dd_ci_runtime`,
joins that package's scope.

Existing overlays are merged before transformation, and every user `-overlay`
spelling is replaced by the merged plan. Generated-path collisions, missing or
ambiguous hooks and already instrumented sources fail during preparation. The
[flag parser](../internal/runner/options.go) follows `go test`'s algorithm: GOFLAGS
(or, when the environment leaves it empty, the value that `go env -w` saved)
first, `-C` only as the first flag, `--flag` spellings, and unknown flags or
everything after `-args`/`--` for the test binary. `TestFlagTableMatchesToolchain`
compares its flag table with the toolchain's help. When the plan needs the
selective tool, a user `-toolexec` (from arguments or GOFLAGS) runs every tool
after ours. Help and explicit Go-file mode run native `go test`.

Preparation requires a Go 1.25 or newer toolchain. Mini uses that source language
while an older client keeps its own language in a temporary workspace. Client
GODEBUG settings, alternate modfiles and overlays still control the test program;
[provisioning](mini-runtime.md#runtime-provisioning) describes the file boundaries.

[Testify preparation](testify.md) detects the suite package in the actual test
import graph and prepares a registration call at its original `Run` entry.
One private `-toolexec` hook substitutes compiler inputs for that package,
covered sources included, and bridges covered rewritten `testing` sources when
needed. Calls for other packages skip plan loading, and on Unix the hook
replaces itself with the native tool. The hook is a small executable that ddto
builds once per version in its user cache, so each call starts without ddto's
package graph; see [the bypass](testify.md#the-bypass-and-cache-contract).
Mini prepares a reachable goleak `Find` entry with the same graph lookup and
hook.

That lookup also finds the full SDK in production dependencies and test-only
helpers. Mini then guards the SDK's CI initialization and transport
configuration through the same hook, with or without Orchestrion, and APM keeps
working. An SDK requirement that no package imports does not activate the
guard. The hook also inserts the [SDK span mirror hooks](sdk-span-mirror.md):
the native test context carries Mini's identity, SDK contexts keep their
parentage, an SDK root span under a test joins the test's trace, and finished
SDK spans are copied into Mini's CI queue with their SDK span IDs instead of
being sent to APM. `DD_CIVISIBILITY_APM_SPANS_ENABLED=true` keeps independent
copies and APM delivery.

Builds that need none of these features run without `-toolexec`. The exception
is a build where go test may take results from its cache while ddto's Git
worker sends requests for the test processes: the hook then runs in its `link`
mode and tells the worker when go test links a test binary.

The suite fingerprint travels through `testing` export data, while compiler and
linker identities stay native, so unrelated packages share Go's cache. The
selected Testify version and API are checked before Go can reuse a cached
suite, and the coverage bridge has its own version contract;
[Testify instrumentation](testify.md) covers their dispatch, cache invalidation
and source ownership. Each rewritten SDK package gets its own compiler marker,
because a transitive marker through `testing` is not enough when Go reuses
unchanged dependency export data. The hook removes these markers before invoking
the compiler and leaves user flags alone. Go applies a package's flags to its
test variants as well: the internal test variant compiles the package's sources,
which receive the same edits, while the external test package and test main
only lose the marker. [Delivery and goleak](delivery.md) describes goleak's
package-only cache marker, delivery pause and exact worker filters.

The plan lives for one invocation. Identical generated content shares a backing
file within that plan. Go still owns its build cache and test-result cache; use
`-count=1` when a test must run again and emit fresh events. With `-c`, Go builds
the instrumented binary and leaves execution to the caller. `-work` preserves
Go's work directory, but the CLI still removes its own overlay plan.
Interrupt, termination and hangup signals are forwarded to Go instead of
ending the CLI first. The plan is removed after Go exits, and `ddto` exits
with Go's status; if a signal terminated Go, `ddto` re-raises it.

## The testing boundary

The advice covers `M.Run`, `T.Run`, `B.Run`, failure methods, formatted errors,
formatted skips, `SkipNow` and `Parallel`. The ownership marker keeps the SDK's
original Orchestrion name because the runtime uses that symbol to recognize
woven testing code.

The extracted runtime owns retries, early flake detection (EFD), skipping through
the Intelligent Test Runner (ITR), quarantine and attempt-to-fix decisions. The
[feature inventory](ci-parity.md#feature-inventory) describes these policies.
The CLI forwards test arguments and starts the build. Formatted error and skip
hooks receive the already formatted text, so an argument's `String` method runs
once.

These hooks are a private ABI. Their signatures, native `testing` layouts and
source locations must be reviewed when Go or the SDK changes. A successful AST
match alone cannot establish compatibility with a new toolchain.

## Native event ownership

CI session, module, suite and test identifiers describe the CI hierarchy.
The edges below mean "contains":

```mermaid
flowchart TB
    Session["Test session"] --> Module["Test module"]
    Module --> SuiteA["Test suite A"]
    Module --> SuiteB["Test suite B"]
    SuiteA --> TestA["Test A"]
    SuiteA --> TestB["Test B"]
    SuiteB --> TestC["Test C"]
```

Distributed trace identity is separate: the propagation package carries a
128-bit trace ID and active span ID. Test-cycle serialization writes hierarchy
IDs as native fields, with the SDK's event-specific ID rules. A hierarchy tag
that is not an unsigned decimal number stays in meta, as the SDK leaves it. End
events identify their session, module or suite; test events retain their own
trace identity. Span events have no hierarchy fields in the test-cycle schema:
a span's own hierarchy tags stay in its meta, as the SDK leaves them.
Retries and parallel-test ownership are managed by the extracted testing hooks,
which also control when a session closes and flushes. Under `ddto`, the
session belongs to the command: each test binary's modules report in it, and
`ddto` sends it once `go test` exits, with `go test`'s status. A test binary
run on its own reports its own session. See
[ddto's test session](../internal/thirdparty/dd-trace-go/ADAPTATIONS.md#ddtos-test-session).

For a span with a client, the lifetime is:

```mermaid
stateDiagram-v2
    [*] --> Mutable
    Mutable --> Mutable: SetTag or SetError
    Mutable --> Sealed: First Finish
    Sealed --> Queued: Client accepts event
    Sealed --> Waiting: Pending bound while delivery succeeds
    Waiting --> Queued: A sender frees space
    Waiting --> Rejected: Delivery fails or client closes
    Sealed --> Rejected: Client rejects event
    Queued --> Sending: Flush or batch threshold
    Sending --> Queued: Failure while client is open
    Sending --> Abandoned: Delivery fails on Close
    Queued --> Abandoned: Cannot send on Close
    Sending --> Delivered: Delivery succeeds
    Rejected --> [*]
    Delivered --> [*]
    Abandoned --> [*]
```

`Finish` seals the span under its mutex. The span holds its own event, which
`Finish` completes in place and the client queues, so nothing is copied.
Setters then become no-ops; getters remain usable, since sealing changes only
fields that they do not read. Repeated `Finish` calls do not enqueue again.
A span without a client can still carry context, but it is not queued.

CI/Git/system strings have a separate immutable snapshot. Spans store local
overrides and read the snapshot through their getters. Delivery projects shared
values into event-kind metadata without changing either. Mixed snapshots
or numeric overrides use local strings for the affected kind/key. The
[metadata diagram and rules](delivery.md#payload-level-common-metadata) explain
that boundary; ordinary child spans receive no CI defaults.

The client has two synchronization boundaries. `mu` protects the open batch,
sealed batches, sender, closure, error and drop state. `sendMu` is a
context-aware token that serializes explicit flushes and idle-checkpoint
deliveries, including ownership of their payload buffer; background senders and
the additional deferred-mode senders encode into their own reusable buffers.
`Finish` never takes the token and never
performs network I/O: it appends to the open batch and seals it once it reaches
the event-count or byte threshold.

In ordinary mode, up to eight background senders deliver sealed batches
concurrently, like the SDK's concurrent flushes, each bounded by
`FlushTimeout`. At most eight sealed batches, including those in flight, plus
the open batch are retained. A finisher that reaches that bound waits for a
sender while the intake accepts payloads, so a slow intake loses no events.
After a failed delivery, and until the next success, an event that reaches the
bound is rejected and counted instead, so an unavailable intake cannot stall
tests. A blackholed intake can delay finishers at the bound until the first
delivery fails, at most `FlushTimeout` (ten seconds by default). A failed batch
returns to the front of the queue, and background retries back off from one to
ten seconds; any successful delivery clears the backoff and the failure state.

Deferred mode starts no background sender and never waits: idle
checkpoints deliver sealed batches, up to eight at once, and finish every send
before the next test starts; the open batch waits for `Close` or an explicit
`Flush`. Its pending queue can exceed the bound, while each outgoing payload
keeps the intake limits.

Ordinary CI telemetry updates use bound handles for their existing tag
combinations. The global swappable handle retains startup replay and follows
client replacement; a test registry reset invalidates the binding. A counter's
value and timestamp stay together under a short mutex, and collection detaches
that point before encoding. The [SDK adaptation record](../internal/thirdparty/dd-trace-go/ADAPTATIONS.md)
describes those lifetimes and the checks needed for an upstream update.

The default event-count limit is 1,000. Byte accounting includes the envelope
and uses generated `Msgsize()` upper bounds plus shared-tag/envelope accounting.
The flush threshold is 2.5 MiB and
the maximum uncompressed test-cycle payload is 5 MiB. A single event that cannot
fit is rejected. Small batches flush at explicit or CI lifecycle boundaries;
the Mini client has no periodic flush worker.

`Close` prevents new events, performs a final flush and releases idle HTTP
connections. Explicit clients report errors through `Flush`, `Close`,
`LastError` and `DroppedEvents`. Hook-driven shutdown logs failures while
preserving the test result. A final delivery failure abandons the pending batch,
releases its events and increments `endpoint_payload.dropped` once. Transport
attempts, event count and rejected events do not multiply that payload counter.
`DroppedEvents` separately includes rejected events and those in abandoned
batches. Repeated close/flush calls cannot resend or recount an abandoned batch.

## Delivery and compression

Test-cycle events use the native client and transport. Coverage and CI telemetry
keep their extracted writers and endpoints. They are separate payload streams;
changing `citransport` does not update those writers.

```mermaid
sequenceDiagram
    participant Batch as Mini batch
    participant Transport
    participant Gzip as Gzip pool
    participant HTTP as HTTP client
    Batch->>Batch: Encode into reusable payload
    Batch->>Transport: Send immutable bytes
    alt Bazel payload-file mode
        Transport->>Transport: Write JSON test payload
    else HTTP delivery
        opt Agentless
            Transport->>Gzip: Acquire, reset and compress
            Gzip-->>Transport: Compressed buffer
        end
        loop Retry while allowed
            Transport->>HTTP: POST with owned reader
            HTTP-->>Transport: Response or error
        end
        Transport->>Transport: Seal all request readers
        opt Agentless
            Transport->>Gzip: Return compressor
        end
    end
    Transport-->>Batch: Delivery result
    Batch->>Batch: Reuse queue or restore failed batch
```

Agentless delivery uses gzip and `/api/v2/citestcycle`. Agent delivery uses
`/evp_proxy/v2/api/v2/citestcycle` and the EVP subdomain header, with uncompressed
MessagePack. Bazel file mode writes JSON under
`TEST_UNDECLARED_OUTPUTS_DIR/payloads/tests/`. Coverage and telemetry use their
corresponding output directories.

HTTP retries reuse the same immutable bytes. The defaults are three attempts,
100 ms initial exponential backoff and a 10-second HTTP timeout. Network errors,
429 and 5xx responses are retryable. Other non-success responses stop delivery;
429 can provide an integer `Retry-After` between zero and 60 seconds. Context
cancellation bounds requests and backoff. Redirects are refused. As in the SDK,
errors keep their cause: a network failure wraps the `net/http` error, and an
HTTP failure reports up to 1000 bytes of the response with its status.

An HTTP implementation may keep reading after `Do` returns. Each reader shares
an owner lock; sealing that owner waits for an active read and makes subsequent
reads return EOF. The payload or gzip buffer can then be reused safely. Delivery
can repeat after an ambiguous network failure, so consumers must not assume
exactly-once transport.

## Propagation into an integration test

`testopt.Context(t)` exposes the active test context. An instrumented test can
read it with `propagation.FromContext`, then inject W3C or Datadog headers into
an outbound request.

```mermaid
flowchart LR
    Test["Test"] --> Context["Active Mini context"]
    Context --> Headers["W3C or Datadog<br/>headers"]
    Headers -->|HTTP| Extract["APM extracts parent"]
    Extract --> Span["Service span"]
```

Inside one process, another tracer keeps its span under its own private
`context.Context` key, so it must extract Mini's identity explicitly, through
its own API or a header carrier; Mini's API provides both context values and
header carriers. The [SDK mirror](sdk-span-mirror.md) instead puts SDK spans
under a test into the test's trace, so the SDK's own propagator sends it, with
the `ciapp-test` origin.
Sampling priority is carried as propagation metadata; Mini has no APM sampling
engine.

## Runtime scope

Mini retains CI policies, coverage, Git/CI metadata, diagnostic logs and CI
telemetry. It reads the supported configuration from environment variables.
APM YAML/Fleet configuration, telemetry heartbeats, dependency inventories,
profiling, security and the general APM tracer are excluded from the port.

Public-intake acceptance, the full Bazel suites of rules_test_optimization,
full fuzz campaigns and arbitrary downstream projects require separate
evidence. See the
[validation contract](validation.md) for exercised cases and
[maintenance guide](maintenance.md) for upgrade requirements.

## Fuzz and executable Examples

[Fuzz and Examples](fuzz-examples.md) follows the native descriptor wrappers,
seed result queue and stdout capture. Its diagrams show normal and fatal
finalization, deferred admission and the private-field access barrier.
