"""pytest plugin ddtest loads to report what collecting a command saw.

ddtest collect loads it through PYTEST_PLUGINS while the command it collects
runs, and reads the JSON report it writes to DDTEST_COLLECTION_REPORT:

    {"finished": true,
     "errors": [{"file": "tests/test_x.py", "message": "ImportError ..."}],
     "collected_files": ["tests/test_y.py"],
     "static_skips": [{"name": "test_z", "suite": "test_y.py", ...}]}

errors are the files that failed to collect, with pytest's message, and file
is relative to the directory pytest started in, which for ddtest collect is
the repository root. A directory stands for its conftest.py when that fails.

collected_files are the files pytest collected at least one item from,
relative to the same directory and sorted, including files whose items are
all skipped or deselected, which ddtrace's discovery leaves out.

static_skips are the tests ddtrace's discovery leaves out because they are
skipped whatever runs, in the records it writes for the others: it is asked
with its own functions, as it writes, so the two lists split session.items
the same way. It is null when ddtrace can't name them, as when the installed
ddtrace lacks those functions or its pytest plugin isn't active.

The plugin only observes: it changes neither what pytest collects nor its exit
status. It writes the report with "finished": false as soon as pytest imports
it, so ddtest can tell a plugin that never loaded from a session that ended
before collection, and again with "finished": true when the session ends,
which pytest reaches even after ddtrace's discovery mode calls pytest.exit.
"""

import json
import os

import pytest

_REPORT = os.environ.get("DDTEST_COLLECTION_REPORT", "")
_errors = []
_collected = set()
_static_skips = [None]
_paths = {}


def _write(finished):
    if not _REPORT:
        return
    temporary = _REPORT + ".tmp"
    with open(temporary, "w", encoding="utf-8") as report:
        json.dump({"finished": finished, "errors": _errors, "collected_files": sorted(_collected),
                   "static_skips": _static_skips[0]}, report)
    os.replace(temporary, _REPORT)


_write(False)


def pytest_configure(config):
    _paths["root"] = str(config.rootpath)
    _paths["start"] = str(config.invocation_params.dir)


def _relative_path(path):
    return os.path.relpath(path, _paths.get("start", os.getcwd())).replace(os.sep, "/")


def _relative(nodeid):
    return _relative_path(os.path.join(_paths.get("root", ""), nodeid.split("::", 1)[0]))


def pytest_collectreport(report):
    if report.failed:
        _errors.append({"file": _relative(report.nodeid), "message": str(report.longrepr)})


def pytest_itemcollected(item):
    # Before deselection, and whatever the item's markers say.
    path = getattr(item, "path", None)
    if path is not None:
        _collected.add(_relative_path(str(path)))


@pytest.hookimpl(hookwrapper=True)
def pytest_collection_finish(session):
    # A wrapper's start runs before every implementation, ddtrace's discovery
    # among them, which writes the tests and ends the session with pytest.exit.
    _static_skips[0] = _static_skips_of(session.items)
    yield


def _static_skips_of(items):
    try:
        from ddtrace.testing.internal.git import get_workspace_path
        from ddtrace.testing.internal.pytest._discovery import _get_suite_source_file
        from ddtrace.testing.internal.pytest._discovery import _is_item_skipped
        from ddtrace.testing.internal.pytest.utils import _get_test_parameters_json
        from ddtrace.testing.internal.pytest.utils import item_to_test_ref
    except Exception:
        return None
    try:
        workspace_path = get_workspace_path()
    except Exception:
        workspace_path = None
    skips = []
    try:
        for item in items:
            if not _is_item_skipped(item):
                continue
            test_ref = item_to_test_ref(item)
            skips.append({
                "name": test_ref.name,
                "suite": test_ref.suite.name,
                "module": test_ref.suite.module.name,
                "parameters": _get_test_parameters_json(item),
                "suiteSourceFile": _get_suite_source_file(item, workspace_path),
            })
    except Exception:
        return None
    return skips


def pytest_sessionfinish(session):
    _write(True)
