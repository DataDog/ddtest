"""Load the repository's test runner, scripts/run-tests, and check that it has the interface ddtest uses."""

import dataclasses
import runpy
import sys

UNSUPPORTED = 3


def unsupported(reason):
    sys.stderr.write("unsupported runner interface: " + reason + "\n")
    raise SystemExit(UNSUPPORTED)


def load_runner():
    namespace = runpy.run_path("scripts/run-tests")
    runner_class = namespace.get("TestRunner")
    if not isinstance(runner_class, type):
        unsupported("scripts/run-tests defines no TestRunner class")
    runner = runner_class()
    if not isinstance(getattr(runner, "environments", None), dict):
        unsupported("TestRunner has no environments by suite")
    if not callable(getattr(runner, "run_tests", None)):
        unsupported("TestRunner has no run_tests")
    return runner


def check_environment(environment):
    for name in ("hash", "python", "runs"):
        if not hasattr(environment, name):
            unsupported("a test environment has no " + name)
    if not dataclasses.is_dataclass(environment) or not isinstance(environment.hash, str):
        unsupported("a test environment is not a dataclass with a hash")
    for run in environment.runs:
        if not dataclasses.is_dataclass(run) or "env" not in {field.name for field in dataclasses.fields(run)}:
            unsupported("a test run is not a dataclass with an env")
        if not isinstance(run.command, str) or not isinstance(run.environment, dict):
            unsupported("a test run has no command and environment")


def find_environment(runner, suite, environment_hash):
    for environment in runner.environments.get(suite, ()):
        check_environment(environment)
        if environment.hash == environment_hash:
            return environment
    sys.stderr.write("suite %r has no test environment %r\n" % (suite, environment_hash))
    raise SystemExit(1)
