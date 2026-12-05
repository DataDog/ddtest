"""Collect a runner's test command inside the environment the runner prepared for it.

The runner runs this worker in place of the command. It records the variables the command would see, runs the
command for collection only, and then probes the Python the command ran.
"""

import json
import os
import shutil
import subprocess
import sys

with open(sys.argv[1]) as stream:
    selection = json.load(stream)

# The second line of the /bin/sh wrapper that uv writes for a relocatable environment's entry point.
RELOCATABLE = "'''exec' \"$(dirname -- \"$(realpath -- \"$0\")\")\"/"
# The second line of the /bin/sh wrapper that pip writes when the interpreter's path doesn't fit on the #! line.
WRAPPED = "'''exec' \""


def entry_point_interpreter(entry_point):
    """The Python a pytest entry point runs, as the interpreter line of its script names it."""
    path = shutil.which(entry_point)
    if path is None:
        sys.exit("cannot find the pytest entry point %s in the runner's environment" % entry_point)
    target = os.path.realpath(path)
    with open(target, "rb") as stream:
        lines = stream.read(4096).decode("utf-8", "replace").split("\n", 3)
    fields = lines[0].strip()[2:].split() if lines[0].startswith("#!") else []
    interpreter = None
    if fields and os.path.basename(fields[0]) == "env":
        interpreter = next((field for field in fields[1:] if not field.startswith("-")), None)
    elif fields and os.path.basename(fields[0]) == "sh" and len(lines) > 1:
        wrapper = lines[1].strip()
        if wrapper.startswith(RELOCATABLE):
            name = wrapper[len(RELOCATABLE):].split(" ", 1)[0].strip("'\"")
            interpreter = os.path.join(os.path.dirname(target), name)
        elif wrapper.startswith(WRAPPED):
            interpreter = wrapper[len(WRAPPED):].split('"', 1)[0]
    elif fields:
        interpreter = fields[0]
    if not interpreter or not os.path.basename(interpreter).startswith("python"):
        sys.exit("cannot identify the Python that the pytest entry point %s runs" % entry_point)
    return interpreter


probe = selection["probe"] or [entry_point_interpreter(selection["entry_point"])]
# The command's variables as the runner set them, before this worker adds its own.
variables = {key: os.environ[key] for key in selection["variables"] if key in os.environ}
with open(selection["variables_file"], "w") as stream:
    json.dump(variables, stream)
# The runner's variables may replace PYTEST_ADDOPTS, so the discovery options are added again.
os.environ["PYTEST_ADDOPTS"] = (os.environ.get("PYTEST_ADDOPTS", "") + " " + selection["addopts"]).strip()
sys.stdout.flush()
status = subprocess.call(["bash", "-c", selection["command"]])
if status != 0:
    sys.exit(status)
# The command may install dependencies as it starts, as uv run does, so the interpreter is probed after it ran.
subprocess.check_call(probe + ["-c", selection["runtime_script"], selection["runtime_file"]])
subprocess.check_call(
    probe + ["-c", selection["packages_script"], selection["packages_file"], selection["plugin_group"], selection["framework"]]
)
