import assert from "node:assert/strict";
import { setImmediate } from "node:timers/promises";
import { test } from "node:test";
import { createClient } from "../internal/shopui/static/client.mjs";

const ORDER = "703c0000-0000-4000-8000-000000000001";
const OTHER_ORDER = "703c0000-0000-4000-8000-000000000002";
const TOKEN = "buyer-token-a";
const OTHER_TOKEN = "buyer-token-b";
const OWNER = "owner-a";
const OTHER_OWNER = "owner-b";

function snapshot(fields = {}) {
  return {
    owner_id: OWNER,
    balance_cents: "0",
    currency: "USD",
    orders: [{ order_id: ORDER, price_cents: "8000", currency: "USD", status: "unpaid" }],
    topups: [],
    movements: [],
    ...fields,
  };
}

function response(status, body, headers = {}) {
  return { status, json: async () => body, headers: new Headers(headers) };
}

function gate() {
  let resolve;
  const promise = new Promise((done) => { resolve = done; });
  return { promise, resolve };
}

function fakeClock() {
  const timers = new Map();
  let time = 0;
  let nextId = 0;
  return {
    now: () => time,
    setTimeout(callback, delay) {
      const id = ++nextId;
      timers.set(id, { callback, at: time + delay });
      return id;
    },
    clearTimeout(id) {
      timers.delete(id);
    },
    async advance(ms) {
      const end = time + ms;
      while (timers.size) {
        const [id, timer] = [...timers.entries()].sort((a, b) => a[1].at - b[1].at)[0];
        if (timer.at > end) break;
        time = timer.at;
        timers.delete(id);
        timer.callback();
        await setImmediate();
      }
      time = end;
      await setImmediate();
    },
  };
}

function harness(clock = fakeClock()) {
  const values = new Map();
  const storage = {
    getItem: (key) => values.get(key) ?? null,
    setItem: (key, value) => values.set(key, value),
    removeItem: (key) => values.delete(key),
  };
  const queued = [];
  const calls = [];
  let uuidCount = 0;
  function makeClient(overrides = {}) {
    const client = createClient({
      fetch: async (path, options) => {
        calls.push({ path, ...options });
        const result = queued.shift();
        if (!result) throw new Error("Запрос без подготовленного ответа");
        return typeof result === "function" ? result(options) : result;
      },
      randomUUID: () => "1d880000-0000-4000-8000-" + String(++uuidCount).padStart(12, "0"),
      storage,
      ...clock,
      ...overrides,
    });
    const states = [];
    client.subscribe((state) => states.push(state));
    return { client, states, state: () => states.at(-1) };
  }
  return {
    ...makeClient(),
    clock,
    calls,
    posts: () => calls.filter(({ method }) => method === "POST"),
    enqueue: (...answers) => queued.push(...answers),
    values,
    storage,
    makeClient,
    uuidCount: () => uuidCount,
  };
}

test("подписка сразу получает состояние, вход и выход меняют снимок", async () => {
  const h = harness();
  const initial = {
    snapshot: null, connecting: false, refreshing: false, stale: false,
    busy: null, retry: null, notice: null,
  };
  assert.deepEqual(h.state(), initial);
  const observed = [];
  const unsubscribe = h.client.subscribe((state) => observed.push(state));
  assert.deepEqual(observed, [initial]);
  unsubscribe();
  const serverSnapshot = snapshot({ balance_cents: "9223372036854775807" });
  h.enqueue(response(200, serverSnapshot));
  const login = h.client.login(TOKEN);
  assert.equal(h.state().connecting, true);
  await login;
  assert.equal(h.state().connecting, false);
  assert.strictEqual(h.state().snapshot, serverSnapshot);
  assert.deepEqual(observed, [initial]);
  assert.equal(h.calls[0].path, "/api/me");
  assert.equal(h.calls[0].method, "GET");
  assert.deepEqual(h.calls[0].headers, { "X-Demo-Token": TOKEN });
  assert.equal(h.calls[0].mode, "same-origin");
  assert.equal(h.calls[0].redirect, "error");
  assert.equal(h.calls[0].cache, "no-store");
  assert.equal(h.values.size, 0);
  h.client.logout();
  assert.deepEqual(h.state(), initial);
  await h.client.refresh();
  await h.client.pay(ORDER);
  assert.equal(h.calls.length, 1);
});

test("AC02 проверяет формат и точные границы суммы до отправки", async () => {
  const h = harness();
  h.enqueue(response(200, snapshot()));
  await h.client.login(TOKEN);
  const invalid = [
    "", "0", "00,00", "-1", "−1", "1,005", "1000000.01", "99999999999999999999",
    " 1", "1\n", "1,2 ", "1 000", "1e2", "+1", ".01", "1.", "12,3.4", "١", 1,
  ];
  for (const amount of invalid) {
    await h.client.topup(amount);
    assert.equal(h.state().notice?.type, "error", JSON.stringify(amount));
  }
  assert.equal(h.calls.length, 1);
  assert.equal(h.uuidCount(), 0);

  const valid = [
    ["0.01", "0.01"],
    ["1000000", "1000000.00"],
    ["000012,3", "12.30"],
    ["12.30", "12.30"],
    ["0".repeat(9000) + "12,34", "12.34"],
  ];
  for (const [amount, expected] of valid) {
    h.enqueue(response(201), response(200, snapshot()));
    await h.client.topup(amount);
    const command = h.posts().at(-1);
    assert.equal(command.path, "/api/topups");
    assert.equal(command.headers["Content-Type"], "application/json");
    assert.deepEqual(JSON.parse(command.body), { amount: expected, currency: "USD" });
  }
  assert.equal(new Set(h.posts().map((call) => call.headers["Idempotency-Key"])).size, valid.length);
  assert.equal(h.values.size, 0);
});

test("202 разрешает неопределённость, GET показывает pending и затем результат сверки", async () => {
  const h = harness();
  h.enqueue(response(200, snapshot()));
  await h.client.login(TOKEN);
  const post = gate();
  const pending = snapshot({ topups: [{ status: "pending" }] });
  h.enqueue(() => post.promise, response(200, pending));
  const command = h.client.topup("100");
  assert.equal(h.state().busy, "topup");
  assert.equal(h.posts().length, 1);
  assert.deepEqual([...h.values.entries()], [[
    "shop.buyer.pending:" + OWNER,
    JSON.stringify({ kind: "topup", amount: "100.00", key: h.posts()[0].headers["Idempotency-Key"] }),
  ]]);
  await h.client.topup("100");
  await h.client.pay(ORDER);
  await h.client.retry();
  assert.equal(h.posts().length, 1);
  assert.equal(h.uuidCount(), 1);

  post.resolve(response(202));
  await command;
  assert.strictEqual(h.state().snapshot, pending);
  assert.equal(h.state().notice.type, "info");
  assert.match(h.state().notice.message, /сохранено/);
  assert.equal(h.state().busy, null);
  assert.equal(h.state().retry, null);
  assert.equal(h.values.size, 0);

  const credited = snapshot({
    balance_cents: "10000",
    topups: [{ status: "credited", source: "reconciliation", run_id: "run-id" }],
    movements: [{ amount_cents: "10000", source: "reconciliation", run_id: "run-id" }],
  });
  h.enqueue(response(200, credited));
  await h.clock.advance(999);
  assert.strictEqual(h.state().snapshot, pending);
  await h.clock.advance(1);
  assert.strictEqual(h.state().snapshot, credited);
  await h.clock.advance(3000);
  assert.deepEqual(h.calls.map(({ path }) => path), ["/api/me", "/api/topups", "/api/me", "/api/me"]);
});

test("потерянный ответ сохраняет пополнение для явного повтора только владельцем", async () => {
  const h = harness();
  h.enqueue(response(200, snapshot()));
  await h.client.login(TOKEN);
  h.enqueue(() => { throw new Error("сеть недоступна"); }, response(200, snapshot()));
  await h.client.topup("12,3");
  const original = h.posts()[0];
  assert.deepEqual(h.state().retry, { kind: "topup", amount: "12.30" });
  assert.match(h.state().notice.message, /Ответ .* потерян/);
  assert.equal(h.values.size, 1);
  assert.doesNotMatch([...h.values.values()][0], new RegExp(TOKEN));
  await h.client.topup("12.30");
  assert.equal(h.uuidCount(), 1);
  h.client.logout();
  assert.equal(h.state().retry, null);

  const reloaded = h.makeClient();
  h.enqueue(response(200, snapshot({ owner_id: OTHER_OWNER })));
  await reloaded.client.login(OTHER_TOKEN);
  assert.equal(reloaded.state().retry, null);
  await reloaded.client.retry();
  assert.equal(h.posts().length, 1);
  assert.equal(h.values.size, 1);

  h.enqueue(response(200, snapshot()));
  await reloaded.client.login(TOKEN);
  assert.deepEqual(reloaded.state().retry, { kind: "topup", amount: "12.30" });
  await h.clock.advance(3000);
  assert.equal(h.posts().length, 1);
  h.enqueue(response(200), response(200, snapshot()));
  await reloaded.client.retry();
  const repeated = h.posts().at(-1);
  assert.equal(repeated.path, original.path);
  assert.equal(repeated.body, original.body);
  assert.deepEqual(repeated.headers, original.headers);
  assert.equal(h.uuidCount(), 1);
  assert.equal(reloaded.state().retry, null);
  assert.equal(h.values.size, 0);
});

test("AC15 сохраняет ключ оплаты при 503, учитывает Retry-After и завершает повтор при 409", async () => {
  const h = harness();
  h.enqueue(response(200, snapshot()));
  await h.client.login(TOKEN);
  h.enqueue(response(503, null, { "Retry-After": "2" }), response(200, snapshot()));
  await h.client.pay(ORDER);
  const original = h.posts()[0];
  assert.equal(original.path, "/api/orders/" + ORDER + "/pay");
  assert.equal(original.body, "{}");
  assert.deepEqual(h.state().retry, { kind: "pay", orderId: ORDER });
  assert.match(h.state().notice.message, /временно недоступен/);
  h.client.logout();

  const reloaded = h.makeClient();
  const funded = snapshot({ balance_cents: "10000" });
  h.enqueue(response(200, funded));
  await reloaded.client.login(TOKEN);
  await h.clock.advance(1999);
  await reloaded.client.retry();
  assert.equal(h.posts().length, 1);
  assert.match(reloaded.state().notice.message, /подождать/);
  await h.clock.advance(1);
  assert.equal(h.posts().length, 1);
  h.enqueue(
    response(409, { error: { code: "insufficient_funds", retryable: false, attempt_id: "attempt-id" } }),
    response(200, funded),
  );
  await reloaded.client.retry();
  assert.deepEqual(h.posts()[1].headers, original.headers);
  assert.equal(h.posts()[1].body, original.body);
  assert.match(reloaded.state().notice.message, /Недостаточно средств/);
  assert.strictEqual(reloaded.state().snapshot, funded);
  assert.equal(reloaded.state().retry, null);
  assert.equal(h.values.size, 0);
  const paid = snapshot({
    balance_cents: "2000",
    orders: [{ order_id: ORDER, price_cents: "8000", currency: "USD", status: "paid" }],
    movements: [{ source: "order", amount_cents: "-8000", order_id: ORDER }],
  });
  h.enqueue(response(200), response(200, paid));
  await reloaded.client.pay(ORDER);
  assert.notEqual(h.posts()[2].headers["Idempotency-Key"], original.headers["Idempotency-Key"]);
  assert.strictEqual(reloaded.state().snapshot, paid);
});

test("окончательный отказ снимает предложение повтора, даже если тело 409 потеряно", async () => {
  const h = harness();
  const server = snapshot();
  h.enqueue(response(200, server));
  await h.client.login(TOKEN);
  const errors = [
    [response(409, { error: { code: "already_paid" } }), /уже оплачен/],
    [response(409, { error: { code: "key_conflict" } }), /ключ уже использован/],
    [{ status: 409, json: async () => { throw new Error("обрыв"); } }, /конфликта/],
    [response(404, { error: { code: "not_found" } }), /не найден/],
    [response(422, { error: { code: "balance_limit_exceeded" } }), /допустимый остаток/],
  ];
  for (const [answer, message] of errors) {
    h.enqueue(answer, response(200, server));
    await h.client.pay(OTHER_ORDER);
    assert.equal(h.posts().at(-1).path, "/api/orders/" + OTHER_ORDER + "/pay");
    assert.match(h.state().notice.message, message);
    assert.equal(h.state().notice.type, "error");
    assert.equal(h.state().retry, null);
    assert.equal(h.values.size, 0);
    assert.strictEqual(h.state().snapshot, server);
  }
  const count = h.calls.length;
  await h.client.pay("../../ops/anything");
  assert.equal(h.calls.length, count);
  assert.match(h.state().notice.message, /Некорректный/);
});

test("чтения не накладываются, команда дожидается старого GET и перечитывает снимок", async () => {
  const h = harness();
  const pending = snapshot({ topups: [{ status: "pending" }] });
  h.enqueue(response(200, pending));
  await h.client.login(TOKEN);
  const before = gate();
  const after = gate();
  h.enqueue(() => before.promise, response(200), () => after.promise);

  await h.clock.advance(1000);
  const joined = h.client.refresh();
  const pay = h.client.pay(ORDER);
  assert.equal(h.state().refreshing, true);
  assert.equal(h.state().busy, "pay");
  await h.clock.advance(2000);
  assert.equal(h.calls.length, 2);
  assert.equal(h.posts().length, 0);
  before.resolve(response(200, pending));
  await joined;
  await setImmediate();
  assert.deepEqual(h.calls.map(({ method }) => method), ["GET", "GET", "POST", "GET"]);
  assert.strictEqual(h.state().snapshot, pending);

  const latest = snapshot({ balance_cents: "2000" });
  after.resolve(response(200, latest));
  await pay;
  assert.strictEqual(h.state().snapshot, latest);
  assert.equal(h.state().refreshing, false);
  assert.equal(h.state().busy, null);
});

test("сбой чтения сохраняет последний снимок, а успешный опрос снимает отметку", async () => {
  const h = harness();
  const pending = snapshot({ topups: [{ status: "pending" }] });
  h.enqueue(response(200, pending), response(503), response(200, { owner_id: OWNER }));
  await h.client.login(TOKEN);
  await h.clock.advance(1000);
  assert.strictEqual(h.state().snapshot, pending);
  assert.equal(h.state().stale, true);
  assert.match(h.state().notice.message, /обновить/);
  await h.clock.advance(1000);
  assert.strictEqual(h.state().snapshot, pending);
  assert.equal(h.state().stale, true);
  const rejected = snapshot({ topups: [{ status: "rejected" }] });
  h.enqueue(response(200, rejected));
  await h.client.refresh();
  assert.strictEqual(h.state().snapshot, rejected);
  assert.equal(h.state().stale, false);
  assert.equal(h.state().notice, null);
  await h.clock.advance(2000);
  assert.equal(h.calls.length, 4);
});

test("при сбое GET после команды видны её исход и предложение обновить данные", async () => {
  const h = harness();
  h.enqueue(response(200, snapshot()), response(409, { error: { code: "insufficient_funds" } }), response(503));
  await h.client.login(TOKEN);
  await h.client.pay(ORDER);
  assert.equal(h.state().stale, true);
  assert.match(h.state().notice.message, /Недостаточно средств/);
  assert.match(h.state().notice.message, /Не удалось обновить/);
  h.enqueue(response(200, snapshot()));
  await h.client.refresh();
  assert.equal(h.state().stale, false);
  assert.match(h.state().notice.message, /Недостаточно средств/);
  assert.doesNotMatch(h.state().notice.message, /Не удалось обновить/);
});

test("смена сеанса игнорирует запоздалый 401 и отменяет запрос предыдущего владельца", async () => {
  const h = harness();
  const oldLogin = gate();
  const other = snapshot({ owner_id: OTHER_OWNER });
  h.enqueue(() => oldLogin.promise, response(200, other));
  const old = h.client.login(TOKEN);
  await setImmediate();
  await h.client.login(OTHER_TOKEN);
  assert.equal(h.calls[0].signal.aborted, true);
  oldLogin.resolve(response(401));
  await old;
  assert.strictEqual(h.state().snapshot, other);
  assert.equal(h.state().notice, null);
  assert.deepEqual(h.calls.map((call) => call.headers["X-Demo-Token"]), [TOKEN, OTHER_TOKEN]);
});

test("выход во время отправки сохраняет ключ, запоздалый успех не меняет другой сеанс", async () => {
  const h = harness();
  const oldPost = gate();
  const other = snapshot({ owner_id: OTHER_OWNER });
  h.enqueue(response(200, snapshot()), () => oldPost.promise, response(200, other));
  await h.client.login(TOKEN);
  const old = h.client.pay(ORDER);
  h.client.logout();
  assert.equal(h.posts()[0].signal.aborted, true);
  assert.equal(h.state().snapshot, null);
  await h.client.login(OTHER_TOKEN);
  oldPost.resolve(response(200));
  await old;
  assert.strictEqual(h.state().snapshot, other);
  assert.equal(h.state().retry, null);
  assert.equal(h.state().notice, null);
  assert.equal(h.values.size, 1);
  assert.equal(h.calls.length, 3);
});

test("401 очищает сеанс и сохраняет ключ только при неопределённом исходе предыдущей отправки", async () => {
  const h = harness();
  const pending = snapshot({ topups: [{ status: "pending" }] });
  h.enqueue(response(200, pending), response(401));
  await h.client.login(TOKEN);
  await h.client.pay(ORDER);
  assert.equal(h.state().snapshot, null);
  assert.equal(h.state().busy, null);
  assert.equal(h.state().retry, null);
  assert.match(h.state().notice.message, /Токен не принят/);
  assert.equal(h.values.size, 0);
  await h.clock.advance(5000);
  assert.equal(h.calls.length, 2);

  h.enqueue(response(200, pending), response(503), response(200, pending), response(401));
  await h.client.login(TOKEN);
  await h.client.pay(ORDER);
  await h.client.retry();
  assert.equal(h.state().snapshot, null);
  assert.equal(h.values.size, 1);
  assert.deepEqual(h.posts()[1].headers, h.posts()[2].headers);

  h.enqueue(response(200, pending), response(401));
  await h.client.login(TOKEN);
  assert.deepEqual(h.state().retry, { kind: "pay", orderId: ORDER });
  await h.clock.advance(1000);
  assert.equal(h.state().snapshot, null);
  await h.clock.advance(2000);
  assert.equal(h.calls.length, 8);
  assert.equal(h.values.size, 1);
});

test("чтение после команды учитывает Retry-After от GET даже без pending", async () => {
  const h = harness();
  const original = snapshot();
  const updated = snapshot({ balance_cents: "2000" });
  h.enqueue(response(200, original), response(503, null, { "Retry-After": "3" }));
  await h.client.login(TOKEN);
  await h.client.refresh();
  h.enqueue(response(200), response(200, updated));
  await h.client.pay(ORDER);
  await h.client.refresh();
  await h.clock.advance(2999);
  assert.equal(h.state().stale, true);
  assert.strictEqual(h.state().snapshot, original);
  assert.deepEqual(h.calls.map(({ method }) => method), ["GET", "GET", "POST"]);
  await h.clock.advance(1);
  assert.strictEqual(h.state().snapshot, updated);
  assert.equal(h.state().stale, false);
  assert.equal(h.state().notice.message, "Заказ оплачен.");
  assert.deepEqual(h.calls.map(({ method }) => method), ["GET", "GET", "POST", "GET"]);
});

test("таймаут POST оставляет тот же ключ для ручного повтора", async () => {
  const h = harness();
  const waitForAbort = ({ signal }) => new Promise((resolve, reject) => {
    signal.addEventListener("abort", () => reject(new Error("таймаут")), { once: true });
  });
  h.enqueue(response(200, snapshot()), waitForAbort, response(200, snapshot()));
  await h.client.login(TOKEN);
  const pay = h.client.pay(ORDER);
  await h.clock.advance(5000);
  await pay;
  assert.equal(h.posts()[0].signal.aborted, true);
  assert.equal(h.state().busy, null);
  assert.deepEqual(h.state().retry, { kind: "pay", orderId: ORDER });
  assert.equal(h.values.size, 1);
});

test("сбой хранилища до POST оставляет покупателю доступ к снимку", async () => {
  const h = harness();
  const client = h.makeClient({
    storage: {
      ...h.storage,
      setItem() { throw new Error("quota"); },
    },
  });
  const server = snapshot();
  h.enqueue(response(200, server));
  await client.client.login(TOKEN);
  await client.client.topup("100");
  assert.equal(h.posts().length, 0);
  assert.strictEqual(client.state().snapshot, server);
  assert.equal(client.state().busy, null);
  assert.match(client.state().notice.message, /Хранилище вкладки недоступно/);
});

test("уведомление следует за конкретным пополнением и не скрывает новые ошибки", async () => {
  const h = harness();
  h.enqueue(response(200, snapshot()));
  await h.client.login(TOKEN);
  const target = { topup_id: ORDER, status: "pending" };
  const unrelated = { topup_id: OTHER_ORDER, status: "credited" };
  h.enqueue(response(201, target), response(200, snapshot({topups: [unrelated, target]})));
  await h.client.topup("12,34");
  assert.equal(h.state().notice.type, "info");
  h.enqueue(response(200, snapshot({topups: [unrelated, {...target, status: "rejected"}]})));
  await h.clock.advance(1000);
  assert.equal(h.state().notice.type, "error");
  assert.match(h.state().notice.message, /отклонил/);
  h.enqueue(response(201, target), response(200, snapshot({topups: [target]})));
  await h.client.topup("12,34");
  await h.client.topup("-1");
  h.enqueue(response(200, snapshot({topups: [{...target, status: "credited"}]})));
  await h.clock.advance(1000);
  assert.match(h.state().notice.message, /Введите сумму/);
});

test("после успешной команды и временного сбоя чтения обновляет снимок без второго POST", async () => {
  const h = harness();
  const credited = snapshot({ balance_cents: "10000", topups: [{ topup_id: "t", status: "credited" }] });
  h.enqueue(response(200, snapshot()), response(201, { topup_id: "t" }),
    response(503, null, { "Retry-After": "2" }), response(200, credited));
  await h.client.login(TOKEN);
  await h.client.topup("100");
  assert.equal(h.state().stale, true);
  await h.clock.advance(1999);
  assert.equal(h.calls.length, 3);
  await h.clock.advance(1);
  assert.strictEqual(h.state().snapshot, credited);
  assert.equal(h.state().stale, false);
  await h.clock.advance(5000);
  assert.deepEqual(h.calls.map(c => c.method), ["GET", "POST", "GET", "GET"]);
});

test("ограничивает фоновые повторы чтения после оплаты без ожидающих пополнений", async () => {
  const h = harness();
  h.enqueue(response(200, snapshot()), response(200), response(503), response(503), response(503));
  await h.client.login(TOKEN);
  await h.client.pay(ORDER);
  await h.clock.advance(999);
  assert.equal(h.calls.length, 3);
  await h.clock.advance(30000);
  assert.equal(h.state().stale, true);
  assert.deepEqual(h.calls.map(c => c.method), ["GET", "POST", "GET", "GET", "GET"]);
  h.enqueue(response(200, snapshot({ balance_cents: "2000" })));
  await h.client.refresh();
  assert.equal(h.state().stale, false);
});

test("создание заказа повторяет исходный ключ и цену только по команде владельца", async () => {
  const h = harness();
  h.enqueue(response(200, snapshot()));
  await h.client.login(TOKEN);
  for (const [name, price] of [[" ", "1"], ["\u200B\u200D", "1"], ["\u0301", "1"], ["a\nb", "1"], ["я".repeat(121), "1"], ["A", "1.005"]]) {
    await h.client.createOrder(name, price);
  }
  assert.equal(h.posts().length, 0);
  h.enqueue(response(503), response(200, snapshot()));
  await Promise.all([h.client.createOrder(" Наушники ", "80,0"), h.client.createOrder("Наушники", "80")]);
  assert.equal(h.posts().length, 1);
  const original = h.posts()[0];
  assert.equal(original.path, "/api/orders");
  assert.deepEqual(JSON.parse(original.body), {name:"Наушники", price:"80.00"});
  const reloaded = h.makeClient();
  h.enqueue(response(200, snapshot({owner_id: OTHER_OWNER})), response(200, snapshot()));
  await reloaded.client.login(OTHER_TOKEN);
  assert.equal(reloaded.state().retry, null);
  await reloaded.client.login(TOKEN);
  assert.equal(reloaded.state().retry.name, "Наушники");
  assert.equal(h.posts().length, 1);
  h.enqueue(response(200), response(200, snapshot()));
  await reloaded.client.retry();
  assert.equal(h.posts()[1].body, original.body);
  assert.deepEqual(h.posts()[1].headers, original.headers);
  assert.equal(h.values.size, 0);
  h.enqueue(response(201), response(200, snapshot()));
  await reloaded.client.createOrder("Наушники", "80.00");
  assert.equal(h.posts()[2].body, original.body);
  assert.notEqual(h.posts()[2].headers["Idempotency-Key"], original.headers["Idempotency-Key"]);
});
