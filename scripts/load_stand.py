"""Данные одноразового Compose-стенда для AC09."""
from contextlib import contextmanager
import json
from pathlib import Path
import platform
import re
import subprocess
import tempfile
import threading
import time

from load_analysis import issue, utc_ns
from payment_stand import Stand


OPS = "/ops/reconciliations"
WAIT_SECONDS = 60
TICK_SECONDS = 5
BURST_LEAD_SECONDS = 0.35
SETTINGS = {
    "SHOP_RECONCILE_INTERVAL": f"{TICK_SECONDS}s",
    "SHOP_RECONCILE_BATCH_SIZE": "25",
    "SHOP_RECONCILE_PARALLELISM": "2",
    "SHOP_RECONCILE_CYCLE_TIMEOUT": "20s",
}

QUEUES = """
WITH sample AS (SELECT clock_timestamp() AS at),
events AS (
    SELECT event_id, facts->'payment'->>'topup_id' AS topup_id,
           facts->'payment'->>'payment_id' AS payment_id, received_at AS since,
           tries, next_try_at
    FROM shop.inbox WHERE processed_at IS NULL
),
payments AS (
    SELECT id AS topup_id, payment_id, created_at AS since
    FROM shop.topups WHERE status = 'pending'
)
SELECT json_build_object(
    'at', sample.at,
    'events', (SELECT json_build_object('count', count(*),
        'oldest_age_seconds', CASE WHEN count(*) > 0 THEN
            greatest(0, extract(epoch FROM sample.at - min(since))) END,
        'pending', coalesce(json_agg(events ORDER BY since), '[]')) FROM events),
    'payments', (SELECT json_build_object('count', count(*),
        'oldest_age_seconds', CASE WHEN count(*) > 0 THEN
            greatest(0, extract(epoch FROM sample.at - min(since))) END,
        'pending', coalesce(json_agg(payments ORDER BY since), '[]')) FROM payments),
    'running_runs', (SELECT coalesce(json_agg(id), '[]') FROM shop.runs WHERE status='running')
) FROM sample
"""

STATE = """
WITH movements AS (
    SELECT l.id AS movement_id, l.delta AS amount_cents, l.posted_at, l.source,
           l.topup_id, l.payment_id, l.run_id, i.event_id
    FROM shop.ledger l LEFT JOIN shop.inbox i ON i.id=l.inbox_id
),
topups AS (
    SELECT id AS topup_id, payment_id, amount AS amount_cents, currency, status FROM shop.topups
),
inbox AS (
    SELECT id AS inbox_id, event_id, received_at, processed_at, tries, result,
           facts->'payment'->>'topup_id' AS topup_id,
           facts->'payment'->>'payment_id' AS payment_id
    FROM shop.inbox
),
mock_payments AS (
    SELECT payment_id, topup_id, amount AS amount_cents, currency, status, updated_at
    FROM mock.mock_payments
),
mock_events AS (
    SELECT event_id, payment_id, status, is_copy, mode, delivery_state, tries, stop_reason
    FROM mock.mock_events WHERE status = 'succeeded'
),
issues AS (
    SELECT id AS issue_id, topup_id, payment_id, event_id, reason, created_at, resolved_at
    FROM shop.issues
),
run_items AS (
    SELECT run_id, topup_id, result, reason, checked_at FROM shop.run_items
),
runs AS (
    SELECT id AS run_id, trigger_kind AS trigger, started_at, finished_at, status,
           interrupted, reason
    FROM shop.runs
)
SELECT json_build_object(
    'balances', (SELECT coalesce(json_agg(balance), '[]') FROM shop.wallets),
    'movements', (SELECT coalesce(json_agg(movements ORDER BY movement_id), '[]') FROM movements),
    'topups', (SELECT coalesce(json_agg(topups ORDER BY topup_id), '[]') FROM topups),
    'inbox', (SELECT coalesce(json_agg(inbox ORDER BY event_id), '[]') FROM inbox),
    'mock_payments', (SELECT coalesce(json_agg(mock_payments ORDER BY payment_id), '[]') FROM mock_payments),
    'mock_events', (SELECT coalesce(json_agg(mock_events ORDER BY event_id), '[]') FROM mock_events),
    'issues', (SELECT coalesce(json_agg(issues ORDER BY created_at), '[]') FROM issues),
    'run_items', (SELECT coalesce(json_agg(run_items ORDER BY run_id, topup_id), '[]') FROM run_items),
    'runs', (SELECT coalesce(json_agg(runs ORDER BY started_at), '[]') FROM runs)
)
"""


class LoadStand(Stand):
    def run(self, *args):
        timeout = 5 if args[:2] == ("docker", "exec") else 240
        return subprocess.check_output(args, cwd=self.path, env=self.env, text=True,
                                       timeout=timeout).strip()

    def ports(self):
        super().ports()
        self.db_id = self.compose("ps", "-q", "db")

    def sql(self, query):
        # Частые снимки не запускают новый процесс Compose, только psql в своей БД.
        return self.run("docker", "exec", self.db_id, "psql", "-XAt", "-U", "postgres",
                        "-d", "payments", "-v", "ON_ERROR_STOP=1", "-c", query)

    def queues(self):
        return json.loads(self.sql(QUEUES))

    def state_snapshot(self):
        return json.loads(self.sql(STATE))

    def runs(self):
        return self.request(OPS, token=self.ops)["runs"]

    def versions_and_resources(self):
        server = self.run("docker", "info", "--format",
                          "{{.ServerVersion}}|{{.OSType}}|{{.Architecture}}|{{.NCPU}}|{{.MemTotal}}")
        engine, os_type, architecture, cpus, memory = server.split("|")
        limits = {}
        for service in ("db", "shop", "mock"):
            cid = self.compose("ps", "-q", service)
            raw = self.run("docker", "inspect", "--format",
                           "{{.Image}}|{{.HostConfig.NanoCpus}}|{{.HostConfig.CpuQuota}}|"
                           "{{.HostConfig.CpusetCpus}}|{{.HostConfig.Memory}}", cid)
            image, nanos, quota, cpuset, mem = raw.split("|")
            limits[service] = dict(image_id=image, nano_cpus=int(nanos), cpu_quota=int(quota),
                                   cpuset_cpus=cpuset, memory_bytes=int(mem))
        return {
            "docker_engine": engine, "compose": self.compose("version", "--short"),
            "docker_vm": dict(os=os_type, arch=architecture, cpus=int(cpus), memory_bytes=int(memory)),
            "services": limits, "python": platform.python_version(), "host": platform.platform(),
            "go_build_image": (self.path / "Dockerfile").read_text().splitlines()[0].split()[1],
            "postgres": self.sql("SHOW server_version"),
        }

    def align_burst(self):
        # Оценка следующего тика по последнему фактическому запуску и часам БД.
        # Половина времени запроса оценивает путь до момента чтения часов.
        before = time.monotonic()
        tick = json.loads(self.sql("""
            SELECT json_build_object('at', clock_timestamp(), 'started_at', max(started_at),
                   'run_id', (array_agg(id ORDER BY started_at DESC))[1])
            FROM shop.runs WHERE trigger_kind IN ('startup', 'timer')
        """))
        after = time.monotonic()
        if not tick["started_at"]:
            raise RuntimeError("no_auto_tick")
        elapsed = (utc_ns(tick["at"]) - utc_ns(tick["started_at"])) / 10**9
        delay = (TICK_SECONDS - BURST_LEAD_SECONDS - elapsed) % TICK_SECONDS
        sleep = max(0, delay - (after - before) / 2)
        time.sleep(sleep)
        return dict(reference_run_id=tick["run_id"], reference_started_at=tick["started_at"],
                    sql_round_trip_seconds=after-before, sleep_seconds=sleep,
                    target_lead_seconds=BURST_LEAD_SECONDS)


class QueueSamples:
    def __init__(self, stand, errors):
        self.stand = stand
        self.errors = errors
        self.samples = []
        self.stop = threading.Event()
        self.lock = threading.Lock()
        self.thread = threading.Thread(target=self.poll, name="ac09-queues")

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *_exc):
        self.stop.set()
        self.thread.join()

    def poll(self):
        checkpoint = time.monotonic() + 1
        while not self.stop.wait(max(0, checkpoint - time.monotonic())):
            self.read("periodic")
            checkpoint += 1
            if checkpoint <= time.monotonic():
                issue(self.errors, "stand", "missed_queue_sampling_interval")
                checkpoint = time.monotonic() + 1

    def read(self, boundary, phase=None):
        try:
            sample = self.stand.queues()
        except Exception as exc:
            issue(self.errors, "stand", "queue_sample_failed", error_type=type(exc).__name__,
                  boundary=boundary, phase=phase)
            return None
        with self.lock:
            self.samples.append(dict(sample, boundary=boundary, phase=phase))
        return sample


@contextmanager
def isolated_stand(automatic, report):
    with tempfile.TemporaryDirectory(prefix="payments-load-") as directory:
        stand = LoadStand(Path(directory))
        stand.env.update(SETTINGS, SHOP_RECONCILE_AUTO=str(automatic).lower())
        report["compose_project"] = stand.env["COMPOSE_PROJECT_NAME"]
        try:
            yield stand
        finally:
            try:
                stand.compose("down", "-v", "--rmi", "local")
            except (subprocess.SubprocessError, OSError) as exc:
                issue(report["errors"], "stand", "cleanup_failed", error_type=type(exc).__name__)


def runtime_diagnostics(logs):
    """Берём коды и ссылки существующих логов, без свободного текста."""
    diagnostics = []
    for line in logs.splitlines():
        if "reconcile attempt" in line or "processing_failed" in line or "lookup_failed" in line:
            fields = dict(re.findall(
                r"\b(run_id|inbox_id|issue_id|reason|attempt|tries|retry_in|http_status)"
                r"=([A-Za-z0-9._:-]+)(?=\s|$)", line))
            if fields and fields.get("reason") != "ok":
                diagnostics.append(fields)
    return diagnostics[-50:]
