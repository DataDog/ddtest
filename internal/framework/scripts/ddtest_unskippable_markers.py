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
_REPORT = os.environ.get("DDTEST_PYTEST_MARKERS_REPORT", "")


def _write(report):
    temporary = _REPORT + ".tmp"
    with open(temporary, "w", encoding="utf-8") as report_file:
        json.dump(report, report_file)
    os.replace(temporary, _REPORT)


def _write_report(config, report):
    # pytest-xdist workers collect again; only the process ddtest started reports.
    if _REPORT and not hasattr(config, "workerinput"):
        _write(report)


# pytest imports -p plugins before it loads the initial conftest files, so this shows that the plugin loaded even when
# one of them fails, and ddtest doesn't collect again without it. A pytest-xdist worker imports it once the report
# exists.
if _REPORT and not os.path.exists(_REPORT):
    _write({"collected": False})


def _item_file(item):
    path = getattr(item, "path", None)  # pytest 7 and later
    return str(path if path is not None else item.fspath)


def _is_unskippable(item):
    # ddtrace also requires a False condition. Accepting any condition keeps every test ddtrace keeps.
    return any(marker.kwargs.get("reason") == _REASON for marker in item.iter_markers(name="skipif"))


_modified = [False]


@pytest.hookimpl(hookwrapper=True, tryfirst=True)
def pytest_collection_modifyitems(session, config, items):
    # pytest skips this hook when it stops collecting early, as with --maxfail, and still calls
    # pytest_collection_finish; the markers the hook adds are then missing.
    outcome = yield
    _modified[0] = outcome.excinfo is None


@pytest.hookimpl(hookwrapper=True)
def pytest_collection_finish(session):
    # pytest calls this hook once pytest_collection_modifyitems has returned, so a modifyitems hook wrapper that adds
    # markers after its yield has run too; a trylast modifyitems hook would run before such a wrapper resumes. A
    # wrapper's start runs before every implementation, ddtrace's discovery among them, which writes the tests and
    # ends the session with pytest.exit.
    if not _modified[0]:
        _write_report(session.config, {"collected": False})
    else:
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
