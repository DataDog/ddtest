"""Keep collection errors fatal and prevent test execution during discovery."""

import json
import os
from pathlib import Path
import platform

import pytest


def _record_collection_metadata(session, report):
    marked_files = {
        Path(item.path).resolve()
        for item in session.items
        if item.get_closest_marker("datadog_itr_unskippable") is not None
    }
    with report.open(encoding="utf-8") as stream:
        tests = [json.loads(line) for line in stream if line.strip()]
    for test in tests:
        source = test.get("suiteSourceFile")
        if source and Path(source).resolve() in marked_files:
            test["unskippable"] = True
    with report.open("w", encoding="utf-8") as stream:
        for test in tests:
            stream.write(json.dumps(test) + "\n")

    runtime = {
        "runtime.name": platform.python_implementation(),
        "runtime.version": platform.python_version(),
        "os.platform": platform.system(),
        "os.architecture": platform.machine(),
        "os.version": platform.release(),
    }
    # The runtime report belongs to this invocation and stays inside the project.
    runtime_report = Path(os.environ["DD_TEST_OPTIMIZATION_DISCOVERY_RUNTIME_FILE"])
    runtime_report.write_text(json.dumps(runtime), encoding="utf-8")


@pytest.hookimpl(hookwrapper=True, tryfirst=True)
def pytest_collection_finish(session):
    outcome = yield
    report = Path(os.environ["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"])
    if session.testsfailed:
        reason = "Test discovery encountered collection errors"
        code = 2
    elif not report.is_file():
        reason = "The test discovery report was not written"
        code = 3
    else:
        try:
            _record_collection_metadata(session, report)
        except Exception as error:
            reason = f"The test discovery metadata could not be written: {error}"
            code = 3
        else:
            if outcome.excinfo is not None:
                return
            reason = "Test discovery complete"
            code = 0
    outcome.force_exception(pytest.exit.Exception(reason, returncode=code))
