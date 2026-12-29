import { orderError } from './client.mjs';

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

function updateTopup(row, topup, demo) {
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

  if (demo && previous?.status !== status) {
    row.querySelector('.pending-help')?.remove();
    if (status === 'pending') {
      const help = element('p', { class: 'pending-help' },
        'В тестовом магазине платёж подтверждает оператор. Сверьте сумму и нажмите «Подтвердить». Если платёж уже подтверждён, дождитесь зачисления. ',
        demo.operatorLink(topup.topup_id));
      row.append(help);
    }
  }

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

function orderDialog(client, locked) {
  const open = button('+ Создать заказ', 'button outline add-order');
  open.setAttribute('aria-haspopup', 'dialog');
  const name = element('input', {
    id: 'order-name', type: 'text', placeholder: 'Наушники', autocomplete: 'off',
    autofocus: '', required: '', 'aria-describedby': 'name-hint',
  });
  const price = element('input', {
    id: 'order-price', type: 'text', placeholder: '80,00', autocomplete: 'off',
    required: '', inputmode: 'decimal', 'aria-describedby': 'price-hint',
  });
  const error = element('p', { role: 'alert', id: 'order-error' });
  const cancel = button('Отмена', 'button quiet');
  const submit = button('Создать', 'button primary', 'submit');
  const form = element('form', { novalidate: '' },
    element('h2', { id: 'create-title' }, 'Создать заказ'),
    element('label', { for: name.id }, 'Название заказа'), name,
    element('p', { class: 'meta', id: 'name-hint' }, 'До 120 символов'),
    element('label', { for: price.id }, 'Стоимость в USD'), price,
    element('p', { class: 'meta', id: 'price-hint' }, 'От 0,01 до 1 000 000,00 USD'),
    error, element('div', { class: 'dialog-actions' }, cancel, submit));
  const dialog = element('dialog', { class: 'panel order-dialog', 'aria-labelledby': 'create-title' }, form);

  function clearError() {
    error.textContent = '';
    for (const field of [name, price]) {
      field.removeAttribute('aria-invalid');
      field.removeAttribute('aria-errormessage');
    }
  }
  open.addEventListener('click', event => {
    if (event.detail > 1 || locked()) return;
    form.reset();
    clearError();
    dialog.showModal();
  });
  form.addEventListener('input', clearError);
  cancel.addEventListener('click', () => { if (!locked()) dialog.close(); });
  dialog.addEventListener('cancel', event => { if (locked()) event.preventDefault(); });
  let submitting = false;
  form.addEventListener('submit', event => {
    event.preventDefault();
    if (locked() || !dialog.open) return;
    const problem = orderError(name.value, price.value);
    if (problem) {
      const field = problem.field === 'name' ? name : price;
      error.textContent = problem.message;
      field.setAttribute('aria-invalid', 'true');
      field.setAttribute('aria-errormessage', error.id);
      field.focus();
      return;
    }
    submitting = true;
    client.createOrder(name.value, price.value);
  });
  function render({ snapshot, busy, retry, notice }) {
    unavailable(open, locked());
    if (!dialog.open) return;
    name.readOnly = price.readOnly = Boolean(busy);
    unavailable(submit, Boolean(busy));
    unavailable(cancel, Boolean(busy));
    submit.textContent = busy ? 'Создаём…' : 'Создать';
    if (busy || (snapshot && !submitting)) return;
    submitting = false;
    if (snapshot && !retry && notice?.type === 'error') {
      error.textContent = notice.message;
      return;
    }
    dialog.close();
    form.reset();
  }
  return { open, dialog, render };
}

export function mount(root, client, demo) {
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
      demo ? 'Введите SHOP_BUYER_TOKEN из .env. Вход сохранится на час в этой вкладке.' :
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
  logout.addEventListener('click', () => {
    demo?.logout('buyer');
    client.logout();
  });
  const refresh = button('Обновить', 'button outline refresh');
  const progress = element('span', { class: 'refresh-result', role: 'status', 'aria-atomic': 'true' });
  let manualRead = null;
  refresh.addEventListener('click', async () => {
    if (!state.snapshot || manualRead || state.busy) return;
    const read = client.refresh();
    if (!read) {
      progress.textContent = 'Сервис просит подождать. Повторите позже.';
      return;
    }
    manualRead = read;
    progress.textContent = 'Обновляем…';
    await read;
    if (manualRead !== read) return;
    manualRead = null;
    unavailable(refresh, Boolean(state.busy));
    progress.textContent = state.stale ? 'Не удалось обновить' :
      'Обновлено в ' + new Date().toLocaleTimeString('ru-RU');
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
  const creation = orderDialog(client, commandsLocked);
  orders.section.prepend(element('div', { class: 'row-title orders-heading' },
    orders.section.firstElementChild, creation.open));
  const topups = listSection('topups-title', 'Пополнения', 'Пополнений пока нет.');
  const movements = listSection('movements-title', 'История баланса', 'Движений по балансу пока нет.');
  const toolbar = element('div', { class: 'toolbar', hidden: '' }, progress, refresh, logout);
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
        ...(demo ? [demo.navigation('shop')] : []), toolbar)),
    element('main', { class: 'main' },
      element('div', { class: 'feedback' }, notice, retryPanel), login, account), creation.dialog,
  );

  function createOrder({ order_id, name, number }) {
    const pay = button('Оплатить', 'button outline');
    const orderLabel = element('summary', { id: `order-label-${order_id}` },
      'Заказ № ' + number);
    const price = element('strong', { class: 'money', id: `order-price-${order_id}` });
    const title = element('bdi', { id: `order-name-${order_id}` }, name);
    pay.setAttribute('aria-describedby', `${title.id} ${price.id} ${orderLabel.id}`);
    const row = element('li', { id: `order-${order_id}`, class: 'operation', tabindex: '-1' },
      element('div', { class: 'row-title order-title' }, element('strong', {}, title), badge('Не оплачен', 'neutral')),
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
    const [heading, controls] = row.children;
    const [price, pay] = controls.children;
    const paid = order.status === 'paid';
    heading.lastElementChild.hidden = paid;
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

    creation.render(state);
    login.hidden = Boolean(snapshot);
    account.hidden = toolbar.hidden = !snapshot;
    loginButton.textContent = connecting ? 'Входим…' : 'Войти';
    tokenInput.readOnly = Boolean(connecting);
    unavailable(loginButton, connecting);
    const paying = busy === 'pay' && !retry;
    const messageText = paying ? 'Оплачиваем заказ…' : message?.message ?? '';
    const pendingId = demo && !stale && !busy && message?.topupId &&
      snapshot?.topups.find(t => t.topup_id === message.topupId && t.status === 'pending')?.topup_id;
    if (pendingId) {
      // Keep the link focused while the buyer page polls the pending payment.
      if (notice.dataset.topup !== pendingId) {
        const link = demo.operatorLink(pendingId);
        link.textContent = 'Перейти к подтверждению';
        notice.replaceChildren('Пополнение сохранено. Подтвердите платёж у оператора. ', link);
        notice.dataset.topup = pendingId;
      }
    } else if (notice.dataset.topup || notice.textContent !== messageText) {
      delete notice.dataset.topup;
      notice.textContent = messageText;
    }
    notice.dataset.type = paying ? 'info' : message?.type ?? '';

    retryPanel.hidden = !snapshot || !retry;
    if (retry && snapshot) {
      const description = retry.kind === 'topup'
        ? `Пополнение на ${retry.amount} USD`
        : retry.kind === 'order' ? `Создание заказа «${retry.name}» на ${retry.price} USD`
        : `Оплата заказа ${retry.orderId}`;
      if (retryMessage.textContent !== description) retryMessage.textContent = description;
      retryButton.textContent = busy ? 'Повторяем…' : 'Повторить запрос';
      unavailable(retryButton, Boolean(busy));
    }

    if (!snapshot) {
      manualRead = null;
      progress.textContent = '';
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
    if (stale || busy || previous.stale) progress.textContent = '';
    unavailable(refresh, Boolean(manualRead || busy));
    if (submitted && previous.busy === 'topup' && !busy && !retry && message?.type !== 'error') {
      amount.value = '';
      submitted = false;
      needsNewAmount = true;
    }
    unavailable(topupButton, commandsLocked() || needsNewAmount);
    topupButton.textContent = busy === 'topup' && !retry ? 'Отправляем…' : 'Пополнить';

    updateList(orders, snapshot.orders, order => `order-${order.order_id}`, createOrder, updateOrder);
    updateList(topups, snapshot.topups, topup => `topup-${topup.topup_id}`, createTopup, (row, item) => updateTopup(row, item, demo));
    // Ledger entries are immutable. Reusing the rows keeps operation links and disclosures focused.
    updateList(movements, snapshot.movements, movement => `movement-${movement.movement_id}`, createMovement);

    if (!previous.snapshot) balanceHeading.focus();
    if (active && account.contains(active) && document.activeElement !== active) {
      active.focus({ preventScroll: true });
    }
    if (!retry && active === retryButton) {
      const previousRetry = previous.retry;
      const order = document.getElementById(`order-${previousRetry?.orderId}`);
      (previousRetry?.kind === 'topup' ? topupButton : previousRetry?.kind === 'order' ? creation.open : order?.querySelector('button') ?? balanceHeading)
        .focus();
    }
  };
}
