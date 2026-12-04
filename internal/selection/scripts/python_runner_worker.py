"""Collect a runner's test command inside the environment the runner prepared for it.

The runner runs this worker in place of the command. It probes the Python the command runs, records the variables
the command would see, and runs the command for collection only.
"""

import json
import os
import subprocess
import sys

with open(sys.argv[1]) as stream:
    selection = json.load(stream)

probe = selection["probe"]
subprocess.check_call(probe + ["-c", selection["runtime_script"], selection["runtime_file"]])
subprocess.check_call(
    probe + ["-c", selection["packages_script"], selection["packages_file"], selection["plugin_group"], selection["framework"]]
)
# The command's variables as the runner set them, before this worker adds its own.
variables = {key: os.environ[key] for key in selection["variables"] if key in os.environ}
with open(selection["variables_file"], "w") as stream:
    json.dump(variables, stream)
# The runner's variables may replace PYTEST_ADDOPTS, so the discovery options are added again.
os.environ["PYTEST_ADDOPTS"] = (os.environ.get("PYTEST_ADDOPTS", "") + " " + selection["addopts"]).strip()
sys.stdout.flush()
os.execvp("bash", ["bash", "-c", selection["command"]])
