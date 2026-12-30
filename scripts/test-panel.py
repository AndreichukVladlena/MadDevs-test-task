"""Проверка панели и двух ролей магазина на одноразовом томе."""
import argparse
import json
from pathlib import Path
import subprocess
import tempfile

from payment_stand import Stand, wait_for

if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--navigation", action="store_true", help="проверить переходы между панелями в Chrome")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="payments-panel-") as directory:
        stand = Stand(Path(directory))
        try:
            stand.run("make", "up")
            stand.ports()
            data = dict(shop="http://" + stand.addr["shop"], mock="http://" + stand.addr["mock"],
                        buyer=stand.buyer, controller=stand.controller, ops=stand.ops)
            script = Path(__file__).with_suffix(".cjs")
            if args.navigation:
                stand.compose("up", "-d", "--wait", "--no-deps", "--scale", "mock=2", "mock")
                alternate = stand.compose("port", "--index", "2", "mock", "8080")
                assert alternate.startswith("127.0.0.1:") and alternate != stand.addr["mock"]
                data["alternate_mock"] = "http://" + alternate
                script = script.with_name("test-navigation.cjs")
            subprocess.run(["node", str(script)], input=json.dumps(data), text=True,
                           env=stand.env, check=True, timeout=130)
            if not args.navigation:
                wait_for(lambda: stand.sql("SELECT count(*) FROM shop.inbox WHERE processed_at IS NULL") == "0")
                stand.balance(0, 5)
                print("OK две суммы по $50, списания $80, $12,50 и $7,50, баланс $0")
        finally:
            stand.compose("down", "-v", "--rmi", "local")
