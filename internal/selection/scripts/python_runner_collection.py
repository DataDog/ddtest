"""Run one test invocation of the repository runner with ddtest's worker in place of its command.

The runner prepares the invocation's environment and runs the worker there, with the variables it would give the
command. The discovery variables of this process join them, so the worker collects into ddtest's report.
"""

from dataclasses import replace
import json
import os
import sys

from ddtest_python_runner import find_environment
from ddtest_python_runner import load_runner

with open(sys.argv[1]) as stream:
    selection = json.load(stream)

runner = load_runner()
environment = find_environment(runner, selection["suite"], selection["environment"])
run = environment.runs[selection["invocation"]]
variables = dict(run.environment)
variables.update({key: os.environ[key] for key in selection["discovery_variables"] if key in os.environ})
worker = replace(run, command=selection["worker_command"], env=tuple(variables.items()))
if not runner.run_tests([replace(environment, runs=(worker,))], test_args=[]):
    raise SystemExit(1)
