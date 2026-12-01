"""Keep collection errors fatal and prevent test execution during discovery."""

import os
from pathlib import Path

import pytest


@pytest.hookimpl(hookwrapper=True, tryfirst=True)
def pytest_collection_finish(session):
    outcome = yield
    if session.testsfailed:
        reason = "Test discovery encountered collection errors"
        code = 2
    elif not Path(os.environ["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"]).is_file():
        reason = "The test discovery report was not written"
        code = 3
    elif outcome.excinfo is None:
        reason = "Test discovery complete"
        code = 0
    else:
        return
    outcome.force_exception(pytest.exit.Exception(reason, returncode=code))
