"""Reports which collected pytest tests carry Datadog's unskippable marker.

ddtest loads this module into the pytest run that collects a command's tests, with
``-p ddtest_unskippable_markers``. Once pytest_collection_modifyitems has finished,
conftest hooks and hook wrappers included, it writes the files of the collected items,
and of the items that carry ``skipif(..., reason="datadog_itr_unskippable")``, to the
file that DDTEST_PYTEST_MARKERS_REPORT names. ddtrace runs those tests even when Test
Impact Analysis lists them as skippable. The module changes nothing in the run.
"""

import json
import os

import pytest

_REASON = "datadog_itr_unskippable"


def _write_report(config, report):
    path = os.environ.get("DDTEST_PYTEST_MARKERS_REPORT")
    # pytest-xdist workers collect again; only the process ddtest started reports.
    if not path or hasattr(config, "workerinput"):
        return
    temporary = path + ".tmp"
    with open(temporary, "w", encoding="utf-8") as report_file:
        json.dump(report, report_file)
    os.replace(temporary, path)


def _item_file(item):
    path = getattr(item, "path", None)  # pytest 7 and later
    return str(path if path is not None else item.fspath)


def _is_unskippable(item):
    # ddtrace also requires a False condition. Accepting any condition keeps every test ddtrace keeps.
    return any(marker.kwargs.get("reason") == _REASON for marker in item.iter_markers(name="skipif"))


def pytest_configure(config):
    # Shows that the plugin loaded, so that ddtest doesn't collect again without it after a failure.
    _write_report(config, {"collected": False})


@pytest.hookimpl(hookwrapper=True)
def pytest_collection_finish(session):
    # pytest calls this hook once pytest_collection_modifyitems has returned, so a modifyitems hook wrapper that adds
    # markers after its yield has run too; a trylast modifyitems hook would run before such a wrapper resumes. A
    # wrapper's start runs before every implementation, ddtrace's discovery among them, which writes the tests and
    # ends the session with pytest.exit.
    items = session.items
    _write_report(
        session.config,
        {
            "collected": True,
            "files": sorted({_item_file(item) for item in items}),
            "unskippable": sorted({_item_file(item) for item in items if _is_unskippable(item)}),
        },
    )
    yield
