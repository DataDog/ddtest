"""pytest plugin ddtest loads to report what collecting a command saw.

ddtest collect loads it through PYTEST_PLUGINS while the command it collects
runs, and reads the JSON report it writes to DDTEST_COLLECTION_REPORT:

    {"finished": true,
     "errors": [{"file": "tests/test_x.py", "message": "ImportError ..."}]}

errors are the files that failed to collect, with pytest's message, and file
is relative to the directory pytest started in, which for ddtest collect is
the repository root. A directory stands for its conftest.py when that fails.

The plugin only observes: it changes neither what pytest collects nor its exit
status. It writes the report with "finished": false as soon as pytest imports
it, so ddtest can tell a plugin that never loaded from a session that ended
before collection, and again with "finished": true when the session ends,
which pytest reaches even after ddtrace's discovery mode calls pytest.exit.
"""

import json
import os

_REPORT = os.environ.get("DDTEST_COLLECTION_REPORT", "")
_errors = []
_paths = {}


def _write(finished):
    if not _REPORT:
        return
    temporary = _REPORT + ".tmp"
    with open(temporary, "w", encoding="utf-8") as report:
        json.dump({"finished": finished, "errors": _errors}, report)
    os.replace(temporary, _REPORT)


_write(False)


def pytest_configure(config):
    _paths["root"] = str(config.rootpath)
    _paths["start"] = str(config.invocation_params.dir)


def _relative(nodeid):
    path = os.path.join(_paths.get("root", ""), nodeid.split("::", 1)[0])
    return os.path.relpath(path, _paths.get("start", os.getcwd())).replace(os.sep, "/")


def pytest_collectreport(report):
    if report.failed:
        _errors.append({"file": _relative(report.nodeid), "message": str(report.longrepr)})


def pytest_sessionfinish(session):
    _write(True)
