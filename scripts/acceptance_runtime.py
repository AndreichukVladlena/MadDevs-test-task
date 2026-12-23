"""Среда и выполнение проверок приёмки."""
from dataclasses import dataclass
from datetime import datetime, timezone
import os
import platform
import re
import signal
import subprocess
import time
from typing import Optional

from acceptance_evidence import confirmed


def utc_now():
    return datetime.now(timezone.utc).isoformat()


def isolated_environment(source):
    prefixes = ("AC_", "COMPOSE_", "MOCK_", "SHOP_", "POSTGRES_", "PG", "MAKE", "PYTHON", "GIT_")
    inherited = ("NODE_OPTIONS", "GOFLAGS", "OPERATOR_TEST_DB", "PAYMENT_TEST_DB",
                 "RECONCILE_TEST_DB", "UI_SCREENSHOTS", "ENV", "BASH_ENV")
    env = {key: value for key, value in source.items() if not key.startswith(prefixes) and key not in inherited}
    env.update(SHOP_PORT="0", MOCK_PORT="0", SHOP_RECONCILE_AUTO="false",
               NO_COLOR="1", PYTHONUTF8="1", PYTHONUNBUFFERED="1")
    return env


def git(root, env, *args):
    return subprocess.check_output(("git", *args), cwd=root, env=env, stderr=subprocess.DEVNULL, timeout=15)


def source_state(root, env):
    commit = git(root, env, "rev-parse", "HEAD").decode("ascii").strip()
    if not re.fullmatch(r"[a-f0-9]{40}|[a-f0-9]{64}", commit):
        raise ValueError("invalid git revision")
    status = git(root, env, "status", "--porcelain", "-z", "--untracked-files=all")
    return {"commit": commit, "dirty": bool(status)}, status


def environment(root, env):
    result = {"python": platform.python_version(), "system": platform.system(),
              "release": platform.release(), "architecture": platform.machine(), "cpus": os.cpu_count(),
              "shop_port": 0, "mock_port": 0, "bind_address": "127.0.0.1",
              "reconciliation_auto_default": False}
    for key, command in (
        ("docker_client", ("docker", "--version")),
        ("docker_engine", ("docker", "version", "--format", "{{.Server.Version}}")),
        ("compose", ("docker", "compose", "version", "--short")),
        ("node", ("node", "--version")),
    ):
        try:
            value = subprocess.check_output(command, cwd=root, env=env, stderr=subprocess.DEVNULL,
                                            timeout=10).decode("ascii").strip()
            match = re.fullmatch(r"(?:Docker version |v)?(\d+(?:\.\d+){1,3})(?:, build [0-9a-f]+)?", value)
            result[key] = match[1] if match else None
        except (OSError, UnicodeError, subprocess.SubprocessError):
            result[key] = None
    return result


@dataclass
class Process:
    code: Optional[int] = None
    reason: Optional[str] = None
    output: str = ""


def run_process(command, root, env, timeout):
    try:
        process = subprocess.Popen(command, cwd=root, env=env, stdin=subprocess.DEVNULL,
                                   stdout=subprocess.PIPE, stderr=subprocess.STDOUT, start_new_session=True)
    except FileNotFoundError:
        return Process(reason="executable_missing")
    except OSError:
        return Process(reason="process_start_failed")
    with process:
        reason = None
        try:
            stdout, _ = process.communicate(timeout=timeout)
        except (subprocess.TimeoutExpired, KeyboardInterrupt) as exc:
            reason = "interrupted" if isinstance(exc, KeyboardInterrupt) else "timeout"
            try:
                os.killpg(process.pid, signal.SIGINT)
            except ProcessLookupError:
                pass
            try:
                stdout, _ = process.communicate(timeout=30)
            except (subprocess.TimeoutExpired, KeyboardInterrupt):
                try:
                    os.killpg(process.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                stdout, _ = process.communicate()
                reason += "_forced_stop"
    return Process(process.returncode, reason, stdout.decode("utf-8", errors="replace"))


def reached_errors(output):
    """Фиксированные категории ошибок, встреченные в выводе дочерней команды."""
    markers = {
        "docker_unavailable": ("Cannot connect to the Docker daemon", "Is the docker daemon running?"),
        "playwright_missing": ("Cannot find module 'playwright'",),
        "chrome_unavailable": ("Chromium distribution 'chrome' is not found", "executable doesn't exist"),
        "assertion_failed": ("AssertionError", "Assertion failed"),
        "compose_start_failed": ("dependency failed to start", "service is unhealthy"),
        "python_subprocess_failed": ("subprocess.CalledProcessError",),
    }
    return [kind for kind, samples in markers.items() if any(marker in output for marker in samples)]


def apply_result(step, report, root, directory, env, revision, run=run_process):
    started = time.monotonic()
    report.update(started_at=utc_now(), status="running")
    artifact = directory / report["artifact"] if report["artifact"] else None
    argv = tuple(str(artifact) if part == "{artifact}" else part for part in step.command)
    child_env = dict(env)
    if step.parser == "sidecar":
        child_env["AC_EVIDENCE_FILE"] = str(artifact)
    proc = run(argv, root, child_env, step.timeout)
    observed, facts, errors = confirmed(step, proc.output, artifact, revision)
    if artifact is not None:
        invalid = any(code in errors for code in (
            "scenario_file_missing_or_invalid", "scenario_version_or_cases_invalid",
            "scenario_cases_incomplete", "load_file_missing_or_invalid",
        ))
        if invalid and (artifact.is_file() or artifact.is_symlink()):
            artifact.unlink()
        report["artifact_available"] = artifact.is_file() and not artifact.is_symlink()
    report.update(finished_at=utc_now(), seconds=round(time.monotonic() - started, 3),
                  exit_code=proc.code, reason=proc.reason, facts=facts,
                  diagnostics=errors + reached_errors(proc.output))
    completed = proc.code == 0 and proc.reason is None
    for case, check in report["checks"].items():
        required = check["required"]
        check["observed"] = [proof for proof in required if proof in observed]
        check["missing"] = [proof for proof in required if proof not in observed]
        check["passed"] = completed and not check["missing"]
        if case in facts.get("cases", {}):
            check["actual"] = facts["cases"][case]["actual"]
        elif "Права shop_app" in check["observed"] and completed:
            check["actual"] = "db/test.sh завершился, UPDATE и DELETE журнала под shop_app отклонены."
        elif check["observed"]:
            check["actual"] = " · ".join(check["observed"])
    report["status"] = "passed" if completed and all(c["passed"] for c in report["checks"].values()) else "failed"
    return proc.reason
