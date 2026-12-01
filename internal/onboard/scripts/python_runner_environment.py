"""Resolve the environment used by a repository-managed invocation."""

import os


GIT_KEYS = (
    "DD_GIT_BRANCH",
    "DD_GIT_TAG",
    "DD_GIT_REPOSITORY_URL",
    "DD_GIT_COMMIT_SHA",
    "DD_GIT_COMMIT_MESSAGE",
    "DD_GIT_COMMIT_AUTHOR_NAME",
    "DD_GIT_COMMIT_AUTHOR_EMAIL",
    "DD_GIT_COMMIT_AUTHOR_DATE",
    "DD_GIT_COMMIT_COMMITTER_NAME",
    "DD_GIT_COMMIT_COMMITTER_EMAIL",
    "DD_GIT_COMMIT_COMMITTER_DATE",
    "DD_GIT_PULL_REQUEST_BASE_BRANCH",
    "DD_GIT_PULL_REQUEST_BASE_BRANCH_SHA",
    "DD_GIT_COMMIT_HEAD_SHA",
)
IDENTITY_KEYS = (
    "DD_SERVICE", "DD_ENV", "_CI_DD_ENV", "DD_TAGS", "_CI_DD_TAGS",
    "DD_CIVISIBILITY_ITR_ENABLED", "_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING",
    "_DD_CIVISIBILITY_ITR_SUITE_MODE", "DD_TEST_MANAGEMENT_ENABLED",
    "DD_TEST_OPTIMIZATION_RUNNER_RUNTIME_TAGS", "DD_TEST_OPTIMIZATION_RUNTIME_TAGS",
    "DD_TRACE_PY_ENABLE_ITR_FOR_JOB", "DD_TRACE_PY_ENABLE_ITR_TEST_SKIPPING_FOR_JOB",
    "PYTEST_ADDOPTS", "PYTEST_PLUGINS", "PYTHONPATH",
) + GIT_KEYS


def invocation_environment(runner, suite, run, overrides):
    in_ci = getattr(runner, "in_ci", False)
    variables = {key: os.environ[key] for key in IDENTITY_KEYS if in_ci and key in os.environ}
    if not in_ci:
        variables.update(DD_SERVICE="", DD_ENV="")
    guard = os.environ.get("DD_TEST_OPTIMIZATION_DISCOVERY_PYTHONPATH", "")
    if guard:
        pythonpath = variables.get("PYTHONPATH", "")
        if pythonpath == guard:
            variables.pop("PYTHONPATH", None)
        elif pythonpath.startswith(guard + os.pathsep):
            variables["PYTHONPATH"] = pythonpath[len(guard) + 1:]
        if "PYTEST_PLUGINS" in variables:
            variables["PYTEST_PLUGINS"] = ",".join(
                part for part in variables["PYTEST_PLUGINS"].split(",")
                if part != "ddtest_pytest_discovery_guard"
            )
    variables.update(overrides)
    config = getattr(runner, "suites", {}).get(suite, {})
    services = set(config.get("services", ()))
    for key, value in config.get("env", {}).items():
        value = str(value)
        if not in_ci and key.endswith("_HOST") and value in services:
            value = "localhost"
        variables[str(key)] = value
    variables.update(run.environment)
    return variables
