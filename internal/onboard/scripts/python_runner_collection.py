# /// script
# requires-python = ">=3.8"
# dependencies = ["packaging", "ruamel.yaml>=0.17.21"]
# ///
"""Collect one configured invocation in its repository-managed environment."""

from dataclasses import replace
import json
import os
import runpy
import shlex
import sys

from ddtest_runner_environment import invocation_environment

with open(sys.argv[1]) as stream:
    selection = json.load(stream)

protocol = {
    key: os.environ[key]
    for key in (
        "DD_TEST_OPTIMIZATION_DISCOVERY_ENABLED",
        "DD_TEST_OPTIMIZATION_DISCOVERY_FILE",
        "DD_TEST_OPTIMIZATION_DISCOVERY_PYTHONPATH",
        "DD_TEST_OPTIMIZATION_DISCOVERY_RUNTIME_FILE",
        "DD_CIVISIBILITY_ENABLED",
        "DD_CIVISIBILITY_AGENTLESS_ENABLED",
        "DD_API_KEY",
    )
    if key in os.environ
}
os.environ.update(selection["variables"])
os.environ.update(protocol)
namespace = runpy.run_path("scripts/run-tests")
runner = namespace["TestRunner"]()
environment = next(
    item
    for item in runner.environments[selection["suite"]]
    if item.hash == selection["environment"]
)
run = environment.runs[selection["invocation"]]
variables = invocation_environment(runner, selection["suite"], run, selection["variables"])

# Keep the worker's plugin and import configuration when loading the collection guard.
guard = os.environ.get("DD_TEST_OPTIMIZATION_DISCOVERY_PYTHONPATH", "")
if guard:
    existing = variables.get("PYTHONPATH", "")
    variables["PYTHONPATH"] = guard + (os.pathsep + existing if existing else "")
plugins = variables.get("PYTEST_PLUGINS", "")
variables["PYTEST_PLUGINS"] = ",".join(
    part for part in ("ddtest_pytest_discovery_guard", plugins) if part
)
for key in (
    "DD_TEST_OPTIMIZATION_DISCOVERY_ENABLED",
    "DD_TEST_OPTIMIZATION_DISCOVERY_FILE",
    "DD_TEST_OPTIMIZATION_DISCOVERY_RUNTIME_FILE",
    "DD_CIVISIBILITY_ENABLED",
    "DD_CIVISIBILITY_AGENTLESS_ENABLED",
    "DD_API_KEY",
):
    if key in os.environ:
        variables[key] = os.environ[key]

probe = """
import json, os, platform, sys
with open(sys.argv[1]) as stream:
    selection = json.load(stream)
tags = {
    "runtime.name": platform.python_implementation(),
    "runtime.version": platform.python_version(),
    "os.platform": platform.system(),
    "os.architecture": platform.machine(),
    "os.version": platform.release(),
}
for key in ("DD_TEST_OPTIMIZATION_RUNNER_RUNTIME_TAGS", "DD_TEST_OPTIMIZATION_RUNTIME_TAGS"):
    if os.environ.get(key):
        tags.update(json.loads(os.environ[key]))
        break
with open(sys.argv[2], "w") as stream:
    json.dump(tags, stream)
argv = selection["argv"]
os.execvpe(argv[0], argv, os.environ)
"""
command = (
    shlex.quote(selection["interpreter"])
    + " -c "
    + shlex.quote(probe)
    + " "
    + shlex.quote(sys.argv[1])
    + " "
    + shlex.quote(selection["runtime_file"])
)
selected = replace(
    environment,
    runs=(replace(run, command=command, env=tuple(variables.items())),),
)
if not runner.run_tests([selected], test_args=[]):
    raise SystemExit(1)
