"""Сводка и файлы протокола."""
import json
from pathlib import Path
import tempfile

from acceptance_plan import CASES


STATUS = {"passed": "Пройден", "failed": "Не пройден", "pending": "Не запущен", "running": "Идёт"}
DIAGNOSTICS = {
    "executable_missing": "Команда отсутствует",
    "process_start_failed": "Не удалось запустить процесс",
    "interrupted": "Прогон прерван",
    "interrupted_forced_stop": "Прогон прерван, процесс пришлось завершить принудительно",
    "timeout": "Превышено время команды",
    "timeout_forced_stop": "Превышено время команды, процесс пришлось завершить принудительно",
    "docker_unavailable": "Docker Engine недоступен",
    "playwright_missing": "Пакет Playwright недоступен для Node.js",
    "chrome_unavailable": "Установленный Chrome не найден",
    "assertion_failed": "Проверка внутри команды завершилась ошибкой",
    "compose_start_failed": "Служба Compose не достигла готовности",
    "python_subprocess_failed": "Вложенная команда завершилась ошибкой",
    "payment_ids_invalid": "Идентификаторы платежей отсутствуют или повторяются",
    "chrome_version_missing": "Нет подтверждения версии Chrome",
    "scenario_file_missing_or_invalid": "Файл 11А отсутствует или не читается",
    "scenario_version_or_cases_invalid": "Неизвестный формат файла 11А",
    "scenario_cases_incomplete": "Неполный набор уникальных записей 11А",
    "load_file_missing_or_invalid": "Файл AC09 отсутствует или не читается",
    "load_incomplete": "В AC09 не подтверждены оба полных профиля",
}


def initial_step(step):
    artifact = None
    if step.parser == "sidecar":
        artifact = f"evidence/{step.id}.json"
    elif step.parser == "load":
        artifact = "ac09.json"
    reference = f"checks/{step.id}.json"
    return dict(
        id=step.id, status="pending", settings=step.settings, timeout_seconds=step.timeout,
        command=[part if part != "{artifact}" else f"$OUTPUT_DIR/{artifact}" for part in step.command],
        env={"AC_EVIDENCE_FILE": f"$OUTPUT_DIR/{artifact}"} if step.parser == "sidecar" else {},
        artifact=artifact, artifact_available=False, reference=reference, diagnostics=[],
        checks={case: {"required": list(required), "observed": [], "missing": list(required),
                       "passed": False, "actual": "Результат не подтверждён."}
                for case, required in step.checks.items()},
    )


def summarize(report):
    report["cases"] = []
    for id, case in CASES.items():
        steps = [step for step in report["steps"] if id in step["checks"]]
        passed = bool(steps) and all(step["checks"][id]["passed"] for step in steps)
        if report["source_changed"]:
            passed = False
        status = "passed" if passed else "failed"
        if report["finished_at"] is None and any(step["status"] in ("pending", "running") for step in steps):
            status = "pending"
        report["cases"].append(dict(id=id, title=case.title, settings=case.settings, expected=case.expected,
                                    status=status, steps=[step["id"] for step in steps]))
    report["passed"] = (report["finished_at"] is not None and report["source_changed"] is False
                        and all(step["status"] == "passed" for step in report["steps"])
                        and all(case["status"] == "passed" for case in report["cases"]))


def atomic_write(path, data):
    with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", dir=path.parent, delete=False) as stream:
        temp = Path(stream.name)
        try:
            stream.write(data)
            stream.close()
            temp.replace(path)
        finally:
            temp.unlink(missing_ok=True)


def save_json(path, value):
    atomic_write(path, json.dumps(value, ensure_ascii=False, indent=2, allow_nan=False) + "\n")


def safe_text(value):
    # Текст 11А остаётся видимым, но Markdown не интерпретирует его как разметку.
    return " ".join(str(value).split()).translate(str.maketrans({
        "&": "&amp;", "<": "&lt;", ">": "&gt;", "|": "&#124;", "`": "&#96;",
        "[": "&#91;", "]": "&#93;", "*": "&#42;", "_": "&#95;",
    }))


def command_line(step):
    parts = [f'{key}="{value}"' for key, value in step["env"].items()]
    parts.extend(f'"{arg}"' if arg.startswith("$OUTPUT_DIR/") else arg for arg in step["command"])
    return " ".join(parts)


def status_line(step):
    state = STATUS[step["status"]]
    if step.get("finished_at"):
        code = step["exit_code"]
        return f"{state}. Код {code if code is not None else 'нет'}, {step['seconds']:.3f} с."
    return state + "."


def case_details(step, id):
    facts = step.get("facts", {})
    if id == "AC01" and "measurement" in facts:
        m = facts["measurement"]
        yield f"Платёж `{facts['payment_ids'][0]}`."
        yield (f"HTTP 202 за {m['ack_ms']:.6f} мс, средства за {m['funds_ms']:.6f} мс, "
               f"событие `{m['event_id']}`.")
    if "chrome" in facts:
        yield f"Chrome {facts['chrome']}."
    if id == "AC06" and "ac06" in facts:
        races = facts["ac06"]
        yield (f"Зафиксировано {races['observed_pairs']}/100 пар перекрывающихся запросов. "
               f"Отсутствующих или неверных пар {races['invalid_or_missing_pairs']}.")
        if races["example"]:
            yield f"Пример из прогона №{races['example']['iteration']}, платёж `{races['example']['payment_id']}`."
            for row in races["example"]["requests"]:
                yield (f"HTTP {row['http_status']}, запрос `{row['request_id']}`, заказ `{row['order_id']}`, "
                       f"с {row['started_at']} по {row['finished_at']}.")
    if id == "AC09":
        for info in facts.get("profiles", []):
            profile = "с автоматикой" if info["profile"] == "automatic" else "без автоматики"
            if "balance_cents" in info:
                yield (f"Профиль {profile}, {info['movements']} зачислений, "
                       f"{info['balance_cents']} центов, восстановлений {info['recoveries']}, "
                       f"пересечений {info['overlap_observations']}.")
            else:
                yield f"Нет итогового снимка для профиля {profile}."
            for phase in info.get("phases", []):
                name = {"initial": "начальная фаза", "burst": "пик", "final": "завершающая фаза"}[phase["name"]]
                yield (f"{name.capitalize()}, {phase['volume']} платежей за {phase['seconds']:.3f} с, "
                       f"{phase['payments_per_second']:.2f} платежа/с, дублей {phase['duplicates']}.")
                for key, label in (("webhook_response", "HTTP-ответ"), ("webhook_availability", "зачисление")):
                    metric = phase[key]
                    if metric["n"] > 0:
                        yield (f"{label.capitalize()}, n={metric['n']}, "
                               f"p95 {metric['p95_ms']:.3f} мс, максимум {metric['max_ms']:.3f} мс.")
                    else:
                        yield f"{label.capitalize()}, n=0."
    if "tests" in facts:
        yield f"Выполнено модульных тестов {facts['tests']}."


def markdown(report):
    source = report["source"]
    summary = ("Идёт прогон" if report["finished_at"] is None else
               "Прогон пройден" if report["passed"] else "Прогон не пройден")
    lines = ["# Протокол приёмки", "", f"**{summary}.**",
             "", f"Ревизия `{source['commit']}`. Рабочее дерево "
             f"{'с изменениями' if source['dirty'] else 'чистое'} при запуске.",
             f"Начало {report['started_at']}. Окончание {report['finished_at'] or 'ожидается'}.",
             "", "Команды идут последовательно. Стенды Compose используют отдельные проекты, "
             "новые тома и случайные порты на 127.0.0.1. Пути команд с `$OUTPUT_DIR` указывают "
             "на абсолютный путь к новому каталогу протокола.", ""]
    if report["source_changed"]:
        lines += ["Ревизия или состояние рабочего дерева изменились во время прогона.", ""]
    env = report["environment"]
    lines += [f"{env['system']} {env['release']} ({env['architecture']}), Python {env['python']}, "
              f"Node.js {env['node'] or 'нет данных'}, Docker Engine {env['docker_engine'] or 'нет данных'}, "
              f"Compose {env['compose'] or 'нет данных'}.",
              "", "[Протокол JSON](protocol.json)", "", "## Команды и результаты", ""]
    by_id = {step["id"]: step for step in report["steps"]}
    for step in report["steps"]:
        lines += [f"- `{command_line(step)}` · {status_line(step)} "
                  f"[Подтверждения и диагностика]({step['reference']})."]
    for case in report["cases"]:
        lines += ["", f"## {case['id']}. {case['title']}", "",
                  f"**{STATUS[case['status']]}.**", "", case["settings"], "",
                  f"**Ожидалось.** {case['expected']}", "", "**Проверки и фактические результаты.**", ""]
        for id in case["steps"]:
            step = by_id[id]
            check = step["checks"][case["id"]]
            lines += [f"- `{command_line(step)}` · {status_line(step)} "
                      f"[Подтверждение]({step['reference']}).",
                      f"  {step['settings']}", f"  {safe_text(check['actual'])}"]
            if step.get("finished_at"):
                lines.append(f"  Запуск {step['started_at']}, завершение {step['finished_at']}.")
            for detail in case_details(step, case["id"]):
                lines.append(f"  {detail}")
            if check["missing"]:
                lines.append("  Не подтверждено " + ", ".join(safe_text(p) for p in check["missing"]) + ".")
            for code in (step.get("reason"), *step["diagnostics"]):
                if code in DIAGNOSTICS:
                    lines.append("  " + DIAGNOSTICS[code] + ".")
            if step["artifact_available"]:
                lines.append(f"  [Исходные подтверждения]({step['artifact']}).")
    return "\n".join(lines) + "\n"


def save(directory, report, step=None):
    summarize(report)
    if step:
        save_json(directory / step["reference"], step)
    save_json(directory / "protocol.json", report)
    atomic_write(directory / "protocol.md", markdown(report))
