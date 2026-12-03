# /// script
# requires-python = ">=3.8"
# dependencies = ["packaging", "ruamel.yaml>=0.17.21"]
# ///
"""List configured runner invocations without preparing test environments."""

import json
import runpy
import sys

from ddtest_runner_environment import invocation_environment

namespace = runpy.run_path("scripts/run-tests")
runner = namespace["TestRunner"]()
jobs = json.load(sys.stdin)
suites = []
for name, environments in runner.environments.items():
    variants = []
    for environment in environments:
        invocations = []
        for index, run in enumerate(environment.runs):
            variables = invocation_environment(runner, name, run, {})
            by_job = {}
            for job in jobs:
                if job.get("variables", {}).get("TEST_SUITE") != name:
                    continue
                effective = invocation_environment(runner, name, run, job.get("variables", {}))
                configure = namespace.get("_configure_ci_itr_environment")
                if configure is not None and getattr(runner, "in_ci", False):
                    configure(effective, environment.python, environment.hash)
                by_job[job["name"]] = effective
            invocations.append({"command": run.command, "variables": variables, "variables_by_job": by_job,
                                "runner_suite": name, "runner_invocation": index})
        variants.append({"hash": environment.hash, "python_version": environment.python,
                         "packages": ", ".join(environment.direct_dependencies),
                         "invocations": invocations})
    suites.append({"name": name, "venvs": variants})
print(json.dumps({"suites": suites}))
