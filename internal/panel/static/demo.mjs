import { $, api, money, node, note, stamp } from './common.mjs';

import { navigation, saved, logout } from './session.mjs';

document.querySelector('.sections').replaceWith(navigation('demo'));
let ops = saved('ops'), buyer = saved('buyer'), timer;
let loadingRuns = false, leaving = false;
let trackingRun = false, completedRecoveries = 0;
$('logout').onclick = async () => {
  leaving = true;
  $('logout').disabled = true;
  clearTimeout(timer);
  await Promise.all([logout('buyer'), logout('ops')]);
  location.reload();
};
function showLogins() {
  $('logout').hidden = !$('ops-login').hidden && !$('check').hidden;
}
const statuses = { success:'Завершена', partial:'Частично', running:'В работе', error:'Ошибка' };
function report(run) {
  const box = node('div',null,'event');
  const line = node('div',null,'row');
  line.append(node('strong',statuses[run.status] || run.status),node('small',stamp(run.started_at)));
  box.append(line,node('p','Восстановлено '+run.recovered+' · Проверено '+run.checked+' из '+run.planned));
  if (run.problematic || run.unprocessed || run.interrupted) {
    box.append(node('small','Проблемных '+run.problematic+' · Не обработано '+run.unprocessed+
      (run.interrupted?' · Запуск прерывался':'')));
  }
  const details = node('details');
  details.append(node('summary','Отчёт '+run.run_id.slice(0,8)),node('div','Запуск '+run.run_id,'mono'));
  for (const entry of run.recoveries || []) {
    details.append(node('strong','+'+money(entry.amount_cents)),
      node('div','Платёж '+entry.payment_id,'mono'),node('div','Движение '+entry.movement_id,'mono'));
  }
  box.append(details);
  return box;
}

async function loadRuns(trigger = false, retry = true) {
  if (leaving || loadingRuns) return;
  loadingRuns = true;
  clearTimeout(timer);
  $('run').disabled = $('refresh').disabled = true;
  $('ops-login').querySelector('button').disabled = true;
  try {
    if (trigger) {
      const result = await api(ops,'/ops/reconciliations',{});
      if (leaving) return;
      trackingRun = true;
      note(result.joined?'Уже идёт сверка.':'Сверка запущена.');
    }
    const {runs} = await api(ops,'/ops/reconciliations');
    if (leaving) return;
    $('ops-login').hidden = true;
    $('ops').hidden = false;
    showLogins();
    trackingRun = runs.some(run=>run.status==='running');
    $('runs').replaceChildren(...(runs.length ? runs.slice(0,10).map(report) : [node('p','Запусков пока нет.')]));
    note(trackingRun?'Проверяем платежи…':'Обновлено в '+new Date().toLocaleTimeString('ru-RU'));
    if (trackingRun) timer = setTimeout(()=>loadRuns(),900);
    // The API returns all runs. A run in another tab can finish between reads.
    const total = runs.reduce((n, run) => run.status === 'running' ? n : n + run.recovered, 0);
    const restored = total > completedRecoveries;
    completedRecoveries = total;
    if (restored && buyer) {
      buyerRefreshPending = true;
      if (!buyerBusy) inspect();
    }
  } catch (e) {
    if (leaving) return;
    if (e.status === 401 || e.status === 403) {
      ops = null;
      $('ops-login').hidden = false;
      $('ops').hidden = true;
      $('runs').replaceChildren();
      showLogins();
    } else if (retry && trackingRun) {
      timer = setTimeout(()=>loadRuns(false,false),900);
    }
    note(e.message,true);
  } finally {
    loadingRuns = false;
    $('run').disabled = $('refresh').disabled = false;
    $('ops-login').querySelector('button').disabled = false;
  }
}
$('ops-login').onsubmit = e=>{
  e.preventDefault();
  ops = $('ops-token').value.trim();
  $('ops-token').value = '';
  loadRuns();
};
$('run').onclick = () => loadRuns(true);
$('refresh').onclick = () => loadRuns();

const info = (text,error=false) => note(text,error,'race-note');
let balance, choices = [];
let buyerBusy = false, buyerFresh = false, buyerRefreshPending = false;

function handleBuyerError(e) {
  buyerFresh = false;
  $('estimate').textContent = '';
  if (e.status === 401 || e.status === 403) {
    buyer = null;
    buyerRefreshPending = false;
    choices = [];
    $('check').hidden = false;
    $('orders').hidden = true;
    $('order-list').replaceChildren();
    $('results').replaceChildren();
    showLogins();
  }
  info($('orders').hidden ? e.message : e.message+' Нажмите «Обновить заказы».',true);
}

function lock() {
  buyerBusy = true;
  $('reload').disabled = $('pay').disabled = $('order-list').disabled = true;
  $('check').querySelector('button').disabled = true;
}

function unlock() {
  buyerBusy = false;
  if (leaving) return;
  // A read already in flight may have taken its snapshot before the recovery.
  if (buyerRefreshPending) {
    inspect();
    return;
  }
  $('reload').disabled = $('check').querySelector('button').disabled = false;
  if (buyerFresh) {
    $('order-list').disabled = false;
    estimate();
  }
}

const selection = () => choices.filter(c=>c.box.checked).map(c=>c.order);

function estimate() {
  const pair = selection();
  for (const {box} of choices) box.disabled = pair.length === 2 && !box.checked;
  $('pay').disabled = true;
  const show = (message, error=false) => note(message, error, 'estimate');
  if (choices.length < 2) return show('Создайте недостающие заказы в магазине и обновите список.');
  if (pair.length !== 2) return show('Выбрано '+pair.length+' из 2. Отметьте два заказа.');
  const [a,b] = pair.map(o=>BigInt(o.price_cents));
  const total = 'Сумма двух заказов — '+money(a+b)+'. ';
  if (a > balance || b > balance) return show(total+'На один из заказов не хватает денег. Выберите более дешёвые заказы или пополните баланс.',true);
  if (a+b <= balance) return show(total+'Средств хватит на оба заказа. Выберите более дорогую пару.',true);
  const variants = [a,b].filter((v,i)=>!i || v!==a).map(v=>money(v)+' (остаток '+money(balance-v)+')');
  show(total+'Ожидается одно списание — '+variants.join(' или ')+'.');
  $('pay').disabled = false;
}

function display(data) {
  const initial = $('orders').hidden;
  const selected = new Set(selection().map(o=>o.order_id));
  $('check').hidden = true;
  $('orders').hidden = false;
  showLogins();
  buyerFresh = true;
  balance = BigInt(data.balance_cents);
  $('balance').textContent = 'Баланс '+money(balance);
  const unpaid = data.orders.filter(o=>o.status==='unpaid');
  $('order-list').replaceChildren(node('legend','Неоплаченные заказы · '+unpaid.length));
  choices = unpaid.map(order=>{
    const row = node('label',null,'order');
    const box = node('input');
    box.type = 'checkbox';
    box.checked = selected.has(order.order_id) || (initial && unpaid.length === 2);
    const label = node('span');
    label.append(node('bdi',order.name),node('small','Заказ № '+order.number));
    row.append(box,label,node('strong',money(order.price_cents)));
    $('order-list').append(row);
    return {box,order};
  });
}
$('order-list').onchange = estimate;
async function readBuyer() {
  buyerRefreshPending = false;
  try {
    const data = await api(buyer,'/api/me');
    if (leaving) return false;
    display(data);
    info('');
    return true;
  } catch (e) {
    if (!leaving) handleBuyerError(e);
    return false;
  }
}

async function inspect(clearResults = false) {
  if (leaving || buyerBusy) return;
  lock();
  if (clearResults) $('results').replaceChildren();
  try {
    await readBuyer();
  } finally {
    unlock();
  }
}
$('check').onsubmit = e=>{
  e.preventDefault();
  buyer = $('race-token').value.trim();
  $('race-token').value = '';
  inspect();
};
$('reload').onclick = () => inspect(true);
$('pay').onclick = async()=>{
  const selected = selection();
  if (leaving || buyerBusy || $('pay').disabled || selected.length !== 2) return;
  lock();
  $('results').replaceChildren();
  info('Проверяем баланс и заказы…');
  try {
    const data = await api(buyer,'/api/me');
    if (leaving) return;
    const current = new Map(data.orders.map(o=>[o.order_id,o]));
    if (buyerRefreshPending || BigInt(data.balance_cents) !== balance || selected.some(o=>{
      const fresh = current.get(o.order_id);
      return fresh?.status !== 'unpaid' || fresh.price_cents !== o.price_cents;
    })) {
      if (buyerRefreshPending) {
        if (!await readBuyer()) return;
      } else {
        display(data);
      }
      info('Баланс или заказы изменились. Оплата не отправлена. Проверьте выбор.',true);
      return;
    }
    info('Отправляем два запроса…');
    const responses = await Promise.allSettled(selected.map(o=>
      api(buyer,'/api/orders/'+o.order_id+'/pay',{},'POST',crypto.randomUUID())));
    if (leaving) return;
    const denied = responses.find(r => r.status === 'rejected' && [401,403].includes(r.reason.status));
    if (denied) {
      handleBuyerError(denied.reason);
      info('Сеанс завершён. Войдите и проверьте состояние заказов перед повтором.',true);
      return;
    }
    responses.forEach((result,i)=>{
      const err = result.reason;
      const text = result.status==='fulfilled' ? 'HTTP 200 · Оплачен · '+money(result.value.amount_cents) :
        err.code==='insufficient_funds' ? 'HTTP 409 · Недостаточно средств' : err.message;
      $('results').append(node('p','№ '+selected[i].number+' · '+text));
    });
    await readBuyer();
  } catch (e) {
    if (!leaving) handleBuyerError(e);
  } finally {
    unlock();
  }
};

if (ops) loadRuns();
if (buyer) inspect();
