#!/usr/bin/env python3
"""Запустить AC01–AC11 и AC14–AC18 и сохранить протокол в новом каталоге."""
import argparse
import os
from pathlib import Path
import signal
import subprocess
import sys

from acceptance_plan import PLAN
from acceptance_report import initial_step, save, save_json
from acceptance_runtime import apply_result, environment, git, isolated_environment, source_state, utc_now


ROOT = Path(__file__).resolve().parents[1]


def new_output(path, root, env):
    if path.exists() or path.is_symlink():
        raise FileExistsError
    path = path.resolve()
    entries = git(root, env, "worktree", "list", "--porcelain", "-z").split(b"\0")
    trees = [Path(os.fsdecode(entry[len(b"worktree "):])) for entry in entries if entry.startswith(b"worktree ")]
    if path.is_relative_to(root) or any(
        parent.exists() and parent.samefile(tree)
        for parent in path.parents for tree in trees if tree.is_dir()
    ):
        raise ValueError("Каталог протокола должен быть вне рабочих деревьев репозитория.")
    path.mkdir(mode=0o700)
    for name in ("checks", "evidence"):
        (path / name).mkdir(mode=0o700)
    return path


def execute(root, directory, env, source, git_status, plan=PLAN):
    report = dict(
        schema_version=1, started_at=utc_now(), finished_at=None, environment=environment(root, env),
        source=source, source_at_end=None, source_changed=False, interrupted=False,
        steps=[initial_step(step) for step in plan],
    )
    for item in report["steps"]:
        save_json(directory / item["reference"], item)
    save(directory, report)
    print(f"Протокол приёмки будет сохранён в {directory}", flush=True)
    try:
        for step, item in zip(plan, report["steps"]):
            print(f"Запуск {step.id}", flush=True)
            reason = apply_result(step, item, root, directory, env, source)
            save(directory, report, item)
            if reason and reason.startswith("interrupted"):
                report["interrupted"] = True
                break
    except KeyboardInterrupt:
        report["interrupted"] = True
    finally:
        try:
            end, status = source_state(root, env)
            report.update(source_at_end=end, source_changed=end != source or status != git_status)
        except (OSError, ValueError, UnicodeError, subprocess.SubprocessError):
            report["source_changed"] = True
        report["finished_at"] = utc_now()
        save(directory, report)
    count = sum(case["status"] == "passed" for case in report["cases"])
    print(f"Подтверждено {count}/{len(report['cases'])} критериев. Протокол {directory / 'protocol.md'}", flush=True)
    return 130 if report["interrupted"] else int(not report["passed"])


def interrupt(_signal, _frame):
    raise KeyboardInterrupt


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output-dir", required=True, type=Path, help="новый каталог вне репозитория")
    args = parser.parse_args()
    if sys.version_info < (3, 9) or not __debug__:
        parser.error("Нужен Python 3.9+ без оптимизации.")
    env = isolated_environment(os.environ)
    try:
        source, status = source_state(ROOT, env)
        directory = new_output(args.output_dir, ROOT, env)
    except FileExistsError:
        parser.error("Каталог протокола уже существует. Укажите новый путь.")
    except FileNotFoundError:
        parser.error("Нужны Git и существующий родительский каталог для протокола.")
    except (OSError, UnicodeError, subprocess.SubprocessError):
        parser.error("Не удалось прочитать Git или создать каталог протокола.")
    except ValueError as exc:
        parser.error(str(exc))
    signal.signal(signal.SIGTERM, interrupt)
    return execute(ROOT, directory, env, source, status)


if __name__ == "__main__":
    sys.exit(main())
