"""List the repository runner's suites, their test environments and the commands each runs, without preparing them."""

import json
import sys

from ddtest_python_runner import check_environment
from ddtest_python_runner import load_runner

# The runner may print as it loads; only the listing goes to stdout.
stdout, sys.stdout = sys.stdout, sys.stderr
runner = load_runner()
suites = []
for name, environments in runner.environments.items():
    listed = []
    for environment in environments:
        check_environment(environment)
        listed.append({"hash": environment.hash, "python": str(environment.python),
                       "invocations": [{"command": run.command} for run in environment.runs]})
    suites.append({"name": name, "environments": listed})
json.dump({"suites": suites}, stdout)
stdout.flush()
