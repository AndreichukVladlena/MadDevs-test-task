"""Проверка страницы в Chrome. Нужны Node.js и доступный ему Playwright."""
import json
from pathlib import Path
import subprocess
import tempfile

from payment_stand import Stand, wait_for


def browser(stand):
    # Временные токены идут по stdin, вне аргументов командной строки и URL.
    settings = dict(shop="http://" + stand.addr["shop"], mock="http://" + stand.addr["mock"],
                    buyer=stand.buyer, controller=stand.controller, ops=stand.ops)
    subprocess.run(["node", str(Path(__file__).with_suffix(".cjs").resolve())],
                   input=json.dumps(settings), text=True, env=stand.env, check=True, timeout=150)


if __name__ == "__main__":
    if not __debug__:
        raise SystemExit("Для тестов отключите режим оптимизации Python")
    with tempfile.TemporaryDirectory(prefix="payments-ui-") as directory:
        stand = Stand(Path(directory))
        try:
            stand.run("make", "up")
            stand.ports()
            browser(stand)
            # Дождаться обработки позднего вебхука перед итоговой сверкой с БД.
            wait_for(lambda: stand.sql("SELECT count(*) FROM shop.inbox "
                                       "WHERE result='duplicate' AND processed_at IS NOT NULL") == "1")
            stand.balance(9000, 5)
            for item in stand.request("/api/me")["topups"]:
                print("payment_id=" + item["payment_id"])
            print("OK поздний вебхук обработан как дубль, в API и БД 5 движений и 9000 центов")
        finally:
            stand.compose("down", "-v", "--rmi", "local")
