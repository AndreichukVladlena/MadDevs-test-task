const UUID_V4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const MAX_AMOUNT_CENTS = "100000000";
const POLL_INTERVAL = 1000;
const REQUEST_TIMEOUT = 5000;
const MAX_TIMER_DELAY = 2 ** 31 - 1;
const INITIAL_STATE = {
  snapshot: null,
  connecting: false,
  refreshing: false,
  stale: false,
  busy: null,
  retry: null,
  notice: null,
};

const READ_ERROR = "Не удалось обновить данные. Попробуйте обновить их ещё раз.";
const AUTH_ERROR = { type: "error", message: "Токен не принят. Введите токен покупателя." };
const STORAGE_ERROR = "Хранилище вкладки недоступно. Команду нельзя безопасно отправить.";
const COMMAND_ERRORS = new Map([
  ["already_paid", "Заказ уже оплачен."],
  ["insufficient_funds", "Недостаточно средств для оплаты заказа."],
  ["key_conflict", "Этот ключ уже использован для команды с другими параметрами."],
  ["not_found", "Заказ не найден."],
  ["balance_limit_exceeded", "Сумма превышает допустимый остаток с учётом ожидающих пополнений."],
  ["invalid_amount", "Сумма отклонена."],
  ["invalid_name", "Проверьте название заказа."],
  ["forbidden", "Действие недоступно покупателю."],
]);

function normalizeAmount(amount) {
  if (typeof amount !== "string" || !/^[0-9]+(?:[.,][0-9]{1,2})?$/.test(amount)) return null;
  const [whole, fraction = ""] = amount.split(/[.,]/);
  const cents = (whole + fraction.padEnd(2, "0")).replace(/^0+/, "");
  if (!cents || cents.length > MAX_AMOUNT_CENTS.length ||
      (cents.length === MAX_AMOUNT_CENTS.length && cents > MAX_AMOUNT_CENTS)) return null;
  const digits = cents.padStart(3, "0");
  return digits.slice(0, -2) + "." + digits.slice(-2);
}

export function orderError(name, price) {
  if (typeof name !== "string" || [...name.trim()].length > 120 ||
      !/(?![\p{Default_Ignorable_Code_Point}\u2800])[\p{L}\p{N}\p{P}\p{S}]/u.test(name) ||
      /[\p{Cc}\p{Cs}\p{Bidi_Control}\u2028\u2029\ufffd]/u.test(name)) {
    return { field: "name", message: "Введите название в одну строку, до 120 символов. Нужен хотя бы один видимый знак." };
  }
  if (normalizeAmount(price) === null) {
    return { field: "price", message: "Введите стоимость от 0,01 до 1 000 000,00 USD, до двух знаков после запятой." };
  }
  return null;
}

function commandParameters(command) {
  if (command.kind === "order") return { kind: "order", name: command.name, price: command.price };
  return command.kind === "topup"
    ? { kind: "topup", amount: command.amount }
    : { kind: "pay", orderId: command.orderId };
}

function parseSavedCommand(raw) {
  let command;
  try {
    command = JSON.parse(raw);
  } catch {
    return null;
  }
  if (typeof command?.key !== "string" || !UUID_V4.test(command.key)) return null;
  const valid = (command.kind === "order" && !orderError(command.name, command.price)) ||
    (command.kind === "topup" && normalizeAmount(command.amount) !== null) ||
    (command.kind === "pay" && typeof command.orderId === "string" && UUID_V4.test(command.orderId));
  if (!valid) return null;
  const saved = { ...commandParameters(command), key: command.key };
  if (Number.isSafeInteger(command.retryAfter) && command.retryAfter > 0) {
    saved.retryAfter = command.retryAfter;
  }
  return saved;
}

function isSnapshot(value) {
  return typeof value?.owner_id === "string" && value.owner_id.length > 0 &&
    typeof value.balance_cents === "string" && value.currency === "USD" &&
    Array.isArray(value.orders) && Array.isArray(value.topups) && Array.isArray(value.movements);
}

export function createClient({
  fetch: send = (...args) => globalThis.fetch(...args),
  storage,
  randomUUID = () => globalThis.crypto.randomUUID(),
  setTimeout: schedule = (...args) => globalThis.setTimeout(...args),
  clearTimeout: cancel = (timer) => globalThis.clearTimeout(timer),
  now = Date.now,
} = {}) {
  const listeners = new Set();
  const getStorage = () => storage === undefined ? globalThis.sessionStorage : storage;
  let state = INITIAL_STATE;
  let session = null;

  function visibleState() {
    if (!state.stale) return state;
    const readError = session?.readAfter > now()
      ? "Сервис попросил подождать перед обновлением данных."
      : READ_ERROR;
    const notice = state.notice
      ? { ...state.notice, message: state.notice.message + " " + readError }
      : { type: "error", message: readError };
    return { ...state, notice };
  }

  function update(patch) {
    state = { ...state, ...patch };
    const visible = visibleState();
    for (const listener of listeners) listener(visible);
  }

  function stopPolling(active) {
    if (active.poll !== null) cancel(active.poll);
    active.poll = null;
  }

  function clearSession() {
    const previous = session;
    session = null;
    if (previous) {
      stopPolling(previous);
      previous.token = null;
      previous.controller.abort();
    }
  }

  function endSession(notice = null) {
    clearSession();
    update({ ...INITIAL_STATE, notice });
  }

  function scheduleRead(active) {
    if (session !== active || state.busy || active.read || active.poll !== null ||
        (!active.readNeeded && !active.readAttemptsLeft && !state.snapshot?.topups.some((topup) => topup?.status === "pending"))) return;
    const delay = Math.max(active.readNeeded ? 0 : POLL_INTERVAL, active.readAfter - now());
    active.poll = schedule(() => {
      active.poll = null;
      if (session !== active) return;
      if (active.readAfter > now()) scheduleRead(active);
      else void startRead(active);
    }, Math.min(delay, MAX_TIMER_DELAY));
  }

  function retryDeadline(response) {
    const header = response.headers?.get?.("Retry-After");
    if (!header || !/^[0-9]+$/.test(header)) return 0;
    return Math.min(Number.MAX_SAFE_INTEGER, now() + Number(header) * 1000);
  }

  async function request(active, path, command) {
    const controller = new AbortController();
    const abort = () => controller.abort();
    active.controller.signal.addEventListener("abort", abort, { once: true });
    const timeout = schedule(abort, REQUEST_TIMEOUT);
    const headers = { "X-Demo-Token": active.token };
    const options = {
      method: "GET",
      headers,
      signal: controller.signal,
      cache: "no-store",
      credentials: "omit",
      mode: "same-origin",
      redirect: "error",
    };
    if (command) {
      headers["Content-Type"] = "application/json";
      headers["Idempotency-Key"] = command.key;
      options.method = "POST";
      const payload = {};
      if (command.kind === "order") Object.assign(payload, { name: command.name, price: command.price });
      if (command.kind === "topup") Object.assign(payload, { amount: command.amount, currency: "USD" });
      options.body = JSON.stringify(payload);
    }
    try {
      const response = await send(path, options);
      let body = null;
      if ((!command && response.status === 200) ||
          (command?.kind === "topup" && [200, 201, 202].includes(response.status)) ||
          (command && response.status >= 400 && response.status < 500 &&
            response.status !== 401 && response.status !== 429)) {
        try {
          body = await response.json();
        } catch {
          // A definitive status still counts even if the body was lost.
        }
      }
      return { status: response.status, body, retryAfter: retryDeadline(response) };
    } finally {
      cancel(timeout);
      active.controller.signal.removeEventListener("abort", abort);
    }
  }

  function restoreCommand(active, ownerId) {
    active.storageKey = "shop.buyer.pending:" + ownerId;
    try {
      active.command = parseSavedCommand(getStorage().getItem(active.storageKey));
      active.storageReadable = true;
    } catch {
      return { type: "error", message: STORAGE_ERROR };
    }
    return active.command
      ? { type: "info", message: "Исход предыдущей команды неизвестен. Её можно повторить вручную." }
      : null;
  }

  async function readSnapshot(active) {
    try {
      const { status, body, retryAfter } = await request(active, "/api/me");
      if (session !== active) return;
      if (status === 401) return endSession(AUTH_ERROR);
      active.readAfter = status === 429 || status === 503 ? retryAfter : 0;
      if (status !== 200 || !isSnapshot(body)) throw new Error();
      if (state.snapshot && state.snapshot.owner_id !== body.owner_id) {
        return endSession({ type: "error", message: "Контекст покупателя изменился. Войдите снова." });
      }
      active.readAttemptsLeft = 0;
      const patch = { snapshot: body, stale: false };
      // Only replace the notice for this command, never an intervening error.
      if (state.notice?.topupId) {
        const topup = body.topups.find(item => item.topup_id === state.notice.topupId);
        if (topup?.status === "rejected") {
          patch.notice = { type: "error", message: "Оператор отклонил пополнение. Баланс не изменился." };
        } else if (topup?.status === "credited") {
          patch.notice = { type: "success", message: topup.source === "reconciliation"
            ? "Сверка восстановила пополнение. Деньги зачислены."
            : "Деньги зачислены на баланс." };
        }
      }
      if (state.connecting) {
        patch.notice = restoreCommand(active, body.owner_id);
        patch.retry = active.command ? commandParameters(active.command) : null;
      }
      update(patch);
    } catch {
      if (session !== active) return;
      if (state.connecting) {
        endSession({ type: "error", message: "Не удалось загрузить данные покупателя. Попробуйте войти снова." });
      } else {
        update({ stale: true });
      }
    }
  }

  function startRead(active) {
    if (active.read) return active.read;
    stopPolling(active);
    active.readNeeded = false;
    if (active.readAttemptsLeft > 0) active.readAttemptsLeft--;
    // Publish the in-flight promise before notifying subscribers.
    active.read = Promise.resolve().then(async () => {
      if (session !== active) return;
      await readSnapshot(active);
      if (session !== active) return;
      active.read = null;
      update({ connecting: false, refreshing: false });
      scheduleRead(active);
    });
    if (!state.connecting) update({ refreshing: true });
    return active.read;
  }

  function saveCommand(active, command) {
    getStorage().setItem(active.storageKey, JSON.stringify(command));
  }

  function resolveCommand(active) {
    active.command = null;
    try {
      getStorage().removeItem(active.storageKey);
    } catch {
      // If the old record survives, a later replay still has the same key.
    }
  }

  async function sendCommand(active, command, isRetry) {
    const path = {
      order: "/api/orders",
      topup: "/api/topups",
      pay: "/api/orders/" + command.orderId + "/pay",
    }[command.kind];
    let response;
    try {
      response = await request(active, path, command);
    } catch {
      return { type: "error", message: "Ответ на команду потерян. Повторите ту же команду вручную." };
    }
    if (session !== active) return null;
    const { status, body, retryAfter } = response;
    if (status === 401) {
      // Authorization rejects this request, but an earlier dispatch may have succeeded.
      if (!isRetry) resolveCommand(active);
      endSession(AUTH_ERROR);
      return null;
    }
    if (status === 429 || status === 503 || status >= 500) {
      if (retryAfter > now()) {
        command = { ...command, retryAfter };
        active.command = command;
        try {
          saveCommand(active, command);
        } catch {
          // The original command was saved before sending it.
        }
      }
      const message = status === 429
        ? "Слишком много запросов. Повторите ту же команду позже."
        : "Сервис временно недоступен. Исход команды неизвестен. Повторите её вручную.";
      return { type: "error", message };
    }
    if (command.kind === "topup" && (status === 200 || status === 201 || status === 202)) {
      resolveCommand(active);
      return {
        type: "info",
        topupId: body?.topup_id,
        message: "Пополнение сохранено. Статус платежа появится в списке пополнений.",
      };
    }
    if (command.kind === "order" && (status === 201 || status === 200)) {
      resolveCommand(active);
      return { type: "success", message: status === 201 ? "Заказ создан." : "Заказ уже сохранён." };
    }
    if (command.kind === "pay" && status === 200) {
      resolveCommand(active);
      return { type: "success", message: "Заказ оплачен." };
    }
    if (status >= 400 && status < 500 && status !== 408) {
      resolveCommand(active);
      const fallback = status === 409 ? "Команда отклонена из-за конфликта." : "Команда отклонена.";
      return { type: "error", message: COMMAND_ERRORS.get(body?.error?.code) ?? fallback };
    }
    return { type: "error", message: "Исход команды неизвестен. Повторите ту же команду вручную." };
  }

  async function runCommand(active, command, isRetry = false) {
    stopPolling(active);
    update({ busy: command.kind, notice: null });
    if (active.read) await active.read;
    if (session !== active) return;
    if (!isRetry) {
      try {
        if (!active.storageReadable) throw new Error();
        saveCommand(active, command);
        active.command = command;
      } catch {
        update({ busy: null, notice: { type: "error", message: STORAGE_ERROR } });
        scheduleRead(active);
        return;
      }
    }
    const notice = await sendCommand(active, command, isRetry);
    if (session !== active) return;
    const retry = active.command ? commandParameters(active.command) : null;
    update({ notice, retry });
    if (session !== active) return;
    // A failed refresh can hide the very first pending top-up. Retry only
    // the snapshot, never the command, even when the previous list was empty.
    active.readAttemptsLeft = 3;
    active.readNeeded = true;
    if (active.readAfter <= now()) await startRead(active);
    if (session !== active) return;
    update({ busy: null });
    scheduleRead(active);
  }

  function beginCommand(parameters) {
    if (!session || state.connecting || state.busy) return;
    if (session.command) {
      update({ notice: { type: "info", message: "Сначала повторите команду с неизвестным исходом." } });
      return;
    }
    let key;
    try {
      key = randomUUID();
      if (typeof key !== "string" || !UUID_V4.test(key)) throw new Error();
    } catch {
      update({ notice: { type: "error", message: "Не удалось создать ключ команды." } });
      return;
    }
    return runCommand(session, { ...parameters, key });
  }

  return {
    subscribe(listener) {
      listeners.add(listener);
      listener(visibleState());
      return () => listeners.delete(listener);
    },
    login(token) {
      if (typeof token !== "string" || !token.trim()) {
        endSession({ type: "error", message: "Введите токен покупателя." });
        return;
      }
      clearSession();
      const active = {
        token: token.trim(),
        controller: new AbortController(),
        storageKey: null,
        storageReadable: false,
        command: null,
        read: null,
        readAfter: 0,
        readNeeded: false,
        readAttemptsLeft: 0,
        poll: null,
      };
      session = active;
      update({ ...INITIAL_STATE, connecting: true });
      if (session === active) return startRead(active);
    },
    logout: () => endSession(),
    refresh() {
      if (!session || state.connecting || state.busy || session.readAfter > now()) return;
      return startRead(session);
    },
    topup(amountString) {
      if (!session || state.connecting || state.busy) return;
      const amount = normalizeAmount(amountString);
      if (amount === null) {
        update({ notice: { type: "error", message: "Введите сумму от 0,01 до 1 000 000,00 USD, до двух знаков после запятой." } });
        return;
      }
      return beginCommand({ kind: "topup", amount });
    },
    createOrder(name, price) {
      if (!session || state.connecting || state.busy) return;
      const error = orderError(name, price);
      if (error) {
        update({ notice: { type: "error", message: error.message } });
        return;
      }
      return beginCommand({ kind: "order", name: name.trim(), price: normalizeAmount(price) });
    },
    pay(orderId) {
      if (!session || state.connecting || state.busy) return;
      if (typeof orderId !== "string" || !UUID_V4.test(orderId)) {
        update({ notice: { type: "error", message: "Некорректный номер заказа." } });
        return;
      }
      return beginCommand({ kind: "pay", orderId });
    },
    retry() {
      if (!session || state.connecting || state.busy || !session.command) return;
      if (session.command.retryAfter > now()) {
        update({ notice: { type: "info", message: "Сервис попросил подождать. Повторите команду позже." } });
        return;
      }
      return runCommand(session, session.command, true);
    },
  };
}
