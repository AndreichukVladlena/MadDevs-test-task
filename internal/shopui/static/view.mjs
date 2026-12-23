const integer = new Intl.NumberFormat('ru-RU');
const decimalSeparator = new Intl.NumberFormat('ru-RU', { minimumFractionDigits: 1 })
  .formatToParts(0).find(({ type }) => type === 'decimal').value;
const dateTime = new Intl.DateTimeFormat('ru-RU', {
  dateStyle: 'medium',
  timeStyle: 'medium',
});

const reviewReasons = new Map([
  ['payment_mismatch', 'Идентификатор платежа отличается от ожидаемого.'],
  ['payment_absent', 'Платёж не найден у оператора.'],
  ['reference_mismatch', 'Идентификатор пополнения у оператора отличается от ожидаемого.'],
  ['owner_mismatch', 'Оператор указал другого владельца платежа.'],
  ['currency_mismatch', 'Валюта платежа отличается от валюты пополнения.'],
  ['amount_mismatch', 'Сумма платежа отличается от суммы пополнения.'],
  ['invalid_status', 'Оператор вернул неизвестный статус платежа.'],
  ['event_conflict', 'Оператор прислал разные данные для одного уведомления.'],
  ['ambiguous_lookup', 'Сверка нашла неоднозначную связь с платежом.'],
  ['final_state_conflict', 'Получены противоречивые итоговые статусы платежа.'],
  ['balance_limit_exceeded', 'Достигнут предел остатка на балансе.'],
]);

function currencyAmount(cents, currency, showSign = false) {
  const value = BigInt(cents);
  const absolute = value < 0n ? -value : value;
  const sign = value < 0n ? '−' : showSign ? '+' : '';
  const fraction = String(absolute % 100n).padStart(2, '0');
  return `${sign}${integer.format(absolute / 100n)}${decimalSeparator}${fraction} ${currency}`;
}

function element(tag, attributes = {}, ...children) {
  const node = document.createElement(tag);
  for (const [name, value] of Object.entries(attributes)) node.setAttribute(name, value);
  node.append(...children);
  return node;
}

function button(label, className = 'button', type = 'button') {
  return element('button', { type, class: className }, label);
}

// Keep controls focusable while a request is pending. The handlers enforce the same guard.
function unavailable(control, value) {
  control.setAttribute('aria-disabled', String(value));
}

function time(iso) {
  return element('time', { datetime: iso }, dateTime.format(new Date(iso)));
}

function badge(label, tone) {
  return element('span', { class: `badge ${tone}` }, label);
}

function reference(label, value, target) {
  return element('div', { class: 'reference' },
    element('dt', {}, label),
    element('dd', {}, target
      ? element('a', { href: `#${encodeURIComponent(target)}` }, value)
      : value));
}

function operationDetails(...references) {
  return element('details', { class: 'operation-details' },
    element('summary', {}, 'Реквизиты'),
    element('dl', {}, ...references.filter(Boolean)));
}

function listSection(id, title, emptyLabel) {
  const empty = element('p', { class: 'empty' }, emptyLabel);
  const list = element('ul', { class: 'operation-list' });
  const section = element('section', { class: 'panel list-panel', 'aria-labelledby': id },
    element('h2', { id }, title), empty, list);
  return { section, empty, list };
}

// Reuse rows by ID and leave their DOM untouched unless they have changed or moved.
function updateList(view, items, key, create, update) {
  const rows = new Map(Array.from(view.list.children, row => [row.id, row]));
  let position = view.list.firstElementChild;
  for (const item of items) {
    const id = key(item);
    const row = rows.get(id) ?? create(item);
    if (update) update(row, item);
    rows.delete(id);
    if (row === position) position = position.nextElementSibling;
    else view.list.insertBefore(row, position);
  }
  for (const row of rows.values()) row.remove();
  view.empty.hidden = items.length > 0;
  view.list.hidden = items.length === 0;
}

function createTopup(topup) {
  return element('li', {
    id: `topup-${topup.topup_id}`, class: 'operation', tabindex: '-1',
  },
  element('div', { class: 'row-title' }),
  element('p', { class: 'meta' }),
  element('p', { class: 'meta' }),
  operationDetails());
}

const topupStatuses = new Map([
  ['pending', ['Ожидает подтверждения', 'warning']],
  ['credited', ['Зачислено', 'positive']],
  ['rejected', ['Отклонено', 'negative']],
]);

const renderedTopups = new WeakMap();

function updateTopup(row, topup) {
  const { status, created_at, credited_at, long_pending, age_seconds, needs_review } = topup;
  const previous = renderedTopups.get(row);
  if (previous && Object.keys(topup).every(key => previous[key] === topup[key])) return;
  renderedTopups.set(row, topup);
  const tags = [badge(...(topupStatuses.get(status) ?? ['Статус неизвестен', 'neutral']))];
  if (status === 'pending' && long_pending) tags.push(badge('Долгое ожидание', 'warning'));
  if (needs_review) tags.push(badge('Требует проверки', 'negative'));
  if (topup.source === 'reconciliation') tags.push(badge('Восстановлено сверкой', 'positive'));

  const [title, created, credited, details] = row.children;
  title.replaceChildren(
    element('strong', { class: 'money' }, currencyAmount(topup.amount_cents, topup.currency)),
    element('div', { class: 'badges' }, ...tags),
  );
  created.replaceChildren('Создано ', time(created_at));
  if (status === 'pending' && age_seconds != null) {
    created.append(` · Ожидание ${integer.format(age_seconds)} с`);
  }
  if (credited_at) credited.replaceChildren('Зачислено ', time(credited_at));
  credited.hidden = !credited_at;

  // Preserve the open disclosure and any selection in its unchanged references.
  if (!previous || previous.payment_id !== topup.payment_id || previous.run_id !== topup.run_id ||
      previous.review_reason !== topup.review_reason || previous.needs_review !== needs_review) {
    const reason = reviewReasons.get(topup.review_reason) ?? topup.review_reason;
    details.lastElementChild.replaceChildren(
      reference('Пополнение', topup.topup_id),
      reference('Платёж', topup.payment_id ?? 'Номер пока не получен'),
      ...[topup.run_id && reference('Запуск сверки', topup.run_id),
        needs_review && reason && reference('Причина проверки', reason)].filter(Boolean),
    );
  }
}

function createMovement(movement) {
  const { topup_id, payment_id, order_id, run_id, occurred_at, source, movement_id } = movement;
  const debit = source === 'order';
  return element('li', { id: `movement-${movement_id}`, class: 'operation movement' },
    element('div', { class: 'row-title' },
      element('strong', { class: 'movement-name' }, debit ? 'Оплата заказа' : 'Пополнение баланса'),
      element('strong', { class: `money ${debit ? '' : 'income'}` },
        currencyAmount(movement.amount_cents, movement.currency, true))),
    element('p', { class: 'meta' }, time(occurred_at), ' · ',
      debit ? 'Списание' : source === 'reconciliation' ? 'Восстановлено сверкой' : 'Подтверждено оператором'),
    element('dl', { class: 'movement-links' },
      ...[
        order_id && reference('Заказ', order_id, `order-${order_id}`),
        topup_id && reference('Пополнение', topup_id, `topup-${topup_id}`),
      ].filter(Boolean)),
    operationDetails(
      reference('Движение', movement_id),
      payment_id && reference('Платёж', payment_id),
      run_id && reference('Запуск сверки', run_id),
    ));
}

export function mount(root, client) {
  let state = {};
  const commandsLocked = () => !state.snapshot || Boolean(state.busy || state.retry);
  const tokenInput = element('input', {
    id: 'buyer-token', type: 'password', autocomplete: 'off', spellcheck: 'false',
    required: '', 'aria-describedby': 'login-hint',
  });
  const loginButton = button('Войти', 'button primary', 'submit');
  const login = element('form', { class: 'panel login', 'aria-labelledby': 'login-title' },
    element('h1', { id: 'login-title' }, 'Вход в магазин'),
    element('p', { id: 'login-hint', class: 'lede' },
      'Введите токен покупателя, чтобы открыть баланс, заказы и историю операций.'),
    element('label', { for: tokenInput.id }, 'Токен покупателя'), tokenInput, loginButton);

  login.addEventListener('submit', event => {
    event.preventDefault();
    if (state.connecting || state.snapshot) return;
    const token = tokenInput.value.trim();
    client.login(token);
    tokenInput.value = '';
  });

  const logout = button('Выйти', 'button quiet');
  logout.addEventListener('click', () => client.logout());
  const refresh = button('Обновить', 'button outline refresh');
  refresh.addEventListener('click', () => {
    if (state.snapshot && !state.refreshing && !state.busy) client.refresh();
  });
  const freshness = element('p', { class: 'freshness', role: 'status' });
  const notice = element('p', { class: 'notice', role: 'status', 'aria-atomic': 'true' });
  const retryMessage = element('p', { id: 'retry-message' });
  const retryButton = button('Повторить запрос', 'button outline');
  retryButton.setAttribute('aria-describedby', retryMessage.id);
  retryButton.addEventListener('click', () => {
    if (state.snapshot && state.retry && !state.busy) client.retry();
  });
  const retryPanel = element('div', { class: 'retry-panel', hidden: '' }, retryMessage, retryButton);

  const balance = element('p', { class: 'balance money', 'aria-live': 'polite' });
  const balanceHeading = element('h1', { id: 'balance-title', tabindex: '-1' }, 'Доступный баланс');
  const amount = element('input', {
    id: 'topup-amount', type: 'text', inputmode: 'decimal', autocomplete: 'off',
    spellcheck: 'false', placeholder: '100,00', 'aria-describedby': 'amount-hint',
  });
  const topupButton = button('Пополнить', 'button primary', 'submit');
  const topupForm = element('form', { class: 'topup-form', 'aria-labelledby': 'topup-form-title' },
    element('h2', { id: 'topup-form-title' }, 'Пополнение баланса'),
    element('label', { for: amount.id }, 'Сумма в USD'),
    element('div', { class: 'amount-controls' }, amount, topupButton),
    element('p', { id: 'amount-hint', class: 'meta' }, 'От 0,01 до 1 000 000,00 USD'));
  // A second click can arrive after the first command has already completed.
  // A new top-up requires fresh input. Preserve any edits made during the request.
  let submitted = false;
  let needsNewAmount = false;
  amount.addEventListener('input', () => {
    submitted = needsNewAmount = false;
    unavailable(topupButton, commandsLocked());
  });
  topupForm.addEventListener('submit', event => {
    event.preventDefault();
    if (commandsLocked() || needsNewAmount) return;
    submitted = true;
    client.topup(amount.value);
  });

  const orders = listSection('orders-title', 'Заказы', 'Заказов пока нет.');
  const topups = listSection('topups-title', 'Пополнения', 'Пополнений пока нет.');
  const movements = listSection('movements-title', 'История баланса', 'Движений по балансу пока нет.');
  const toolbar = element('div', { class: 'toolbar', hidden: '' }, refresh, logout);
  const account = element('div', { class: 'account', hidden: '' },
    freshness,
    element('section', { class: 'hero', 'aria-labelledby': balanceHeading.id },
      element('div', { class: 'balance-card' }, balanceHeading, balance,
        element('p', { class: 'balance-hint' }, 'Средства для оплаты заказов')),
      topupForm),
    element('div', { class: 'dashboard-grid' }, orders.section, topups.section),
    movements.section);

  root.replaceChildren(
    element('header', { class: 'site-header' },
      element('div', { class: 'header-content' },
        element('span', { class: 'brand' },
          element('span', { class: 'brand-mark', 'aria-hidden': 'true' }), 'Магазин'),
        toolbar)),
    element('main', { class: 'main' },
      element('div', { class: 'feedback' }, notice, retryPanel), login, account),
  );

  function createOrder({ order_id }) {
    const pay = button('Оплатить', 'button outline');
    const orderLabel = element('summary', { id: `order-label-${order_id}` },
      'Заказ № ' + order_id.slice(-6));
    const price = element('strong', { class: 'money', id: `order-price-${order_id}` });
    pay.setAttribute('aria-describedby', `${price.id} ${orderLabel.id}`);
    const row = element('li', { id: `order-${order_id}`, class: 'operation', tabindex: '-1' },
      element('div', { class: 'row-title' }, price, pay),
      element('details', { class: 'operation-details' }, orderLabel,
        element('p', { class: 'order-id meta' }, order_id)));
    pay.addEventListener('click', event => {
      if (event.detail > 1) return;
      if (!commandsLocked() && pay.getAttribute('aria-disabled') === 'false') client.pay(order_id);
    });
    return row;
  }

  function updateOrder(row, order) {
    const [price, pay] = row.firstElementChild.children;
    const paid = order.status === 'paid';
    const formattedPrice = currencyAmount(order.price_cents, order.currency);
    if (price.textContent !== formattedPrice) price.textContent = formattedPrice;
    const label = paid ? 'Оплачено' : 'Оплатить';
    if (pay.textContent !== label) pay.textContent = label;
    pay.classList.toggle('paid', paid);
    pay.tabIndex = paid ? -1 : 0;
    unavailable(pay, commandsLocked() || order.status !== 'unpaid');
  }

  return function render(nextState) {
    const previous = state;
    const active = document.activeElement;
    state = nextState;
    const { snapshot, connecting, refreshing, stale, busy, retry, notice: message } = state;

    login.hidden = Boolean(snapshot);
    account.hidden = toolbar.hidden = !snapshot;
    loginButton.textContent = connecting ? 'Входим…' : 'Войти';
    tokenInput.readOnly = Boolean(connecting);
    unavailable(loginButton, connecting);
    const paying = busy === 'pay' && !retry;
    const messageText = paying ? 'Оплачиваем заказ…' : message?.message ?? '';
    if (notice.textContent !== messageText) notice.textContent = messageText;
    notice.dataset.type = paying ? 'info' : message?.type ?? '';

    retryPanel.hidden = !snapshot || !retry;
    if (retry && snapshot) {
      const description = retry.kind === 'topup'
        ? `Пополнение на ${retry.amount} USD`
        : `Оплата заказа ${retry.orderId}`;
      if (retryMessage.textContent !== description) retryMessage.textContent = description;
      retryButton.textContent = busy ? 'Повторяем…' : 'Повторить запрос';
      unavailable(retryButton, Boolean(busy));
    }

    if (!snapshot) {
      if (previous.snapshot) {
        submitted = needsNewAmount = false;
        amount.value = '';
        tokenInput.value = '';
        for (const view of [orders, topups, movements]) view.list.replaceChildren();
        balance.textContent = '';
        retryMessage.textContent = '';
      }
      if (previous.snapshot || (previous.connecting && !connecting && active === loginButton)) {
        tokenInput.focus();
      }
      return;
    }

    const formattedBalance = currencyAmount(snapshot.balance_cents, snapshot.currency);
    if (balance.textContent !== formattedBalance) balance.textContent = formattedBalance;
    const freshnessText = stale ? 'Данные устарели. Показан последний полученный снимок.' : '';
    if (freshness.textContent !== freshnessText) freshness.textContent = freshnessText;
    refresh.setAttribute('aria-busy', String(refreshing));
    unavailable(refresh, Boolean(refreshing || busy));
    if (submitted && previous.busy === 'topup' && !busy && !retry && message?.type !== 'error') {
      amount.value = '';
      submitted = false;
      needsNewAmount = true;
    }
    unavailable(topupButton, commandsLocked() || needsNewAmount);
    topupButton.textContent = busy === 'topup' && !retry ? 'Отправляем…' : 'Пополнить';

    updateList(orders, snapshot.orders, order => `order-${order.order_id}`, createOrder, updateOrder);
    updateList(topups, snapshot.topups, topup => `topup-${topup.topup_id}`, createTopup, updateTopup);
    // Ledger entries are immutable. Reusing the rows keeps operation links and disclosures focused.
    updateList(movements, snapshot.movements, movement => `movement-${movement.movement_id}`, createMovement);

    if (!previous.snapshot) balanceHeading.focus();
    if (active && account.contains(active) && document.activeElement !== active) {
      active.focus({ preventScroll: true });
    }
    if (!retry && active === retryButton) {
      const previousRetry = previous.retry;
      const order = document.getElementById(`order-${previousRetry?.orderId}`);
      (previousRetry?.kind === 'topup' ? topupButton : order?.querySelector('button') ?? balanceHeading)
        .focus();
    }
  };
}
