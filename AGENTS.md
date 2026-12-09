# AGENTS.md

This file provides guidance to AI agents when working with code in this repository.

## Project Overview

This is the DDTest (`ddtest`), a command-line tool that implements Datadog Test Optimization to automatically identify and skip tests that are unlikely to fail based on code changes. The tool integrates with Datadog's CI Visibility to provide Test Impact Analysis.

For Go, `ddtest instrument` reports a project's tests itself. It comes from the Go module in `ddto/` (`github.com/DataDog/ddtest/ddto`), with its own tests, workflow and [agent guide](ddto/AGENTS.md); work on it follows that guide's "Changing this repository" section.

## Dev Commands

### Build

```bash
make build
```

This creates the `ddtest` binary in the current directory.

### Testing

```bash
make test # Runs only tests, without linting
```

### Linting and Formatting

```bash
make lint    # Runs linter (automatically runs vet and fmt as well)
make vet     # Runs go vet
make fmt     # Formats code with go fmt
```

### Running from Source

```bash
make run              # Runs with go run main.go
go run main.go plan   # Run plan command directly
```

### Single Test Execution

```bash
go test ./internal/runner/  # Test specific package
go test -v ./...           # Verbose testing
cd ddto && go test ./...   # The Go instrumentation's module, which make test does not run
```

## Development

- Uses `dd-trace-go/v2` for Datadog tracing and CI Visibility
- Use the Go version specified in `go.mod`
- Use `strings` and `slices` packages, don't write your own string manipulation functions
- Always run `make test` after any change. Any new functionality must be covered by test.
- Always run `make lint` after any change. Address any linting issues found.

## Pull Requests

When opening a pull request for this repository, use exactly these sections:

1. `What`: Briefly describe the user-visible behavior change.
2. `Why`: Explain the customer problem and motivation. Link to relevant external docs when they are part of the rationale.
3. `E2E testing`: Outline what manual QA should check, from the user's side.

Keep `E2E testing` an outline, not a script:

- Start with the user-facing flow: the commands a user runs, in order, and what they should see, one line each.
- Then list the edge cases worth checking: failure paths, unusual inputs and interactions with other features, one line each with the expected outcome.
- Name the setup in a sentence, such as "a small pytest repository with two same-basename test files in packages". Leave out shell scripts, file contents and full command lines; QA works those out.
- Use commands and features that exist on this PR's branch. For a change with no public entry point, name what QA should inspect and how to reach it. For a documentation-only change, say what to review.
- Do not list automated checks (unit tests, `make test`, `make lint`, CI status). They belong in the PR checks or a separate comment.

## Architecture

### Core Components

- **main.go**: Entry point using cobra CLI framework; hands `ddtest instrument`, which the Go instrumentation also uses to start ddtest again in its own modes, and the go shim that it makes of ddtest, to `ddto/cli` before cobra runs
- **ddto/**: The Go instrumentation's own module, behind `ddtest instrument`
- **scripts/**: The install scripts that each release carries, and their tests
- **internal/ciprovider/**: Integrations with CI providers (GitHub Actions for example)
- **internal/cmd/**: Command definitions and CLI setup
- **internal/ext/**: Tools for interfacing with external world (OS)
- **internal/framework/**: Test framework-spcific code for test discovery and running tests (RSpec, etc.)
- **internal/platform/**: Platform-specific code for environment (Ruby, Python, etc.)
- **internal/runner/**: Core test runner logic and optimization
- **internal/selection/**: Collects CI test commands into inventories and decides which can skip, for `ddtest collect` and `ddtest select`
- **internal/settings/**: Configuration management with viper
- **internal/testoptimization/**: Datadog API integration

### Key Interfaces

- `Runner`: Main entrypoint for this tool
- `Platform`: Handles platform-specific test discovery and tagging
- `TestOptimizationClient`: Manages Datadog API communication for skippable tests
- Commands resolve the platform and framework before constructing a planner or runner. Workers check prerequisites after resolving their environment overrides. Discovery checks use the selected environment where required.
