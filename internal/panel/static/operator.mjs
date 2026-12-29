import { $, api, money, node, note, stamp } from './common.mjs';

import { navigation, saved, logout } from './session.mjs';

document.querySelector('.sections').replaceWith(navigation('operator'));
const target = /^#topup=([0-9a-f-]{36})$/.exec(location.hash);
if (target) $('search').value = target[1];

const labels = { pending:'Ожидает', authorized:'Авторизован', succeeded:'Подтверждён', failed:'Отклонён' };
const hints = {
  send:'Мок отправит уведомление в магазин сразу после смены статуса.',
  hold:'Откройте уведомление ниже и отправьте его, когда будете готовы.',
  drop:'Магазин узнает результат при сверке. Поздний вебхук можно отправить вручную.',
};
const normal = { create_reply:'normal', lookup:'normal', after_batches:0, retry_after_seconds:null, delivery_retry:true };
let token = '', page = 0, selected = '', latest, busy = false, reading = false, revision = 0;
let listKey = '', detailKey = '', searchTimer;
const reports = new Map();

function badge(status) {
  return node('span',labels[status],'badge '+status);
}
function pick(id) {
  selected = id;
  $('delivery').value = 'send';
  $('hint').textContent = hints.send;
  note('');
  render();
}
function render() {
  const {payments,has_more,faults} = latest;
  $('warning').textContent = faults.create_reply !== 'normal' || faults.lookup !== 'normal' || !faults.delivery_retry
    ? 'Изменены условия теста. Проверьте раздел «Сбои».' : '';
  const key = JSON.stringify(payments.map(p=>[p.payment_id,p.status]));
  if (listKey !== key) {
    listKey = key;
    const items = payments.map(p=>{
      const row = node('button',null,'payment');
      row.dataset.id = p.payment_id;
      row.dataset.status = p.status;
      row.append(node('strong',money(p.amount_cents)),badge(p.status),
        node('small',p.payment_id.slice(0,8),'mono'),node('small',stamp(p.created_at)));
      row.onclick = () => {
        if (busy) return;
        pick(p.payment_id);
        if (matchMedia('(max-width: 760px)').matches) $('choice').scrollIntoView({block:'start'});
      };
      return row;
    });
    $('rows').replaceChildren(...(items.length ? items : [node('p',$('search').value || page ? 'Совпадений нет' : 'Платежей пока нет','none')]));
  }
  $('pager').hidden = !page && !has_more;
  $('page').textContent = String(page+1);
  $('prev').disabled = page===0;
  $('next').disabled = !has_more;
  const p = payments.find(row=>row.payment_id===selected) || payments[0];
  $('empty').querySelector('p').textContent = $('search').value
    ? 'По этому ID платёж пока не найден. Проверьте ID или очистите поиск, чтобы увидеть все платежи.'
    : 'Создайте пополнение в магазине. Оно появится здесь автоматически.';
  if (selected !== p?.payment_id) {
    selected = p?.payment_id;
    $('delivery').value = 'send';
    $('hint').textContent = hints.send;
  }
  $('choice').hidden = !p;
  $('empty').hidden = Boolean(p);
  for (const row of $('rows').querySelectorAll('button')) row.setAttribute('aria-pressed',String(row.dataset.id===selected));
  if (!p) return;
  const signature = JSON.stringify(p);
  if (detailKey === signature) return;
  detailKey = signature;
  $('amount').textContent = money(p.amount_cents);
  $('status').replaceChildren(badge(p.status));
  $('pid').textContent = selected;
  $('tid').textContent = p.topup_id;
  $('actions').hidden = !['pending','authorized'].includes(p.status);
  document.querySelector('[data-result="authorized"]').hidden = p.status!=='pending';
  const events = p.events.filter(e=>e.status!=='pending');
  $('history').hidden = !events.length;
  $('events').replaceChildren(...events.map(eventView));
}

function eventView(e) {
  const box = node('div',null,'event');
  const summary = e.mode==='send'
    ? ({waiting:'В очереди',delivered:'Доставлено',dropped:'Попытки исчерпаны'}[e.state]+' · попыток '+e.tries)
    : e.mode==='hold' ? 'Задержано' : 'Пропущено';
  const row = node('div',null,'row');
  row.append(badge(e.status),node('small','Автодоставка · '+summary));
  const controls = node('div',null,'buttons');
  const repeat = e.mode==='send' || reports.has(e.event_id);
  for (const [label,copy] of [[repeat?'Повторить':'Отправить сейчас',false],['Новый ID',true]]) {
    const button = node('button',label);
    button.title = copy ? 'Отправить копию с новым ID события' : 'Отправить исходное событие без изменений';
    button.onclick = () => act(async()=>{
      const result = await api(token,'/test/events/'+e.event_id+'/deliver',{ new_event_id:copy, retry:false });
      const accepted = result.http_status>=200 && result.http_status<300 && !result.error;
      const msg = (copy?'Копия':'Вебхук')+' · '+(result.http_status?'HTTP '+result.http_status:'нет ответа')+
        (accepted?' · Принято магазином':' · Доставка не подтверждена');
      reports.set(e.event_id,msg+' · '+result.event_id);
      detailKey = '';
      render();
      note(msg,!accepted);
    });
    controls.append(button);
  }
  box.append(row,node('div',e.event_id,'mono'),controls);
  if (reports.has(e.event_id)) box.append(node('small',reports.get(e.event_id)));
  return box;
}

function formValues(p) {
  $('create').value = p.create_reply;
  $('lookup').value = p.lookup;
  $('batches').value = p.after_batches;
  $('delay').value = p.retry_after_seconds ?? '';
  $('retry').checked = p.delivery_retry;
}

async function sync(manual=false) {
  if (!token || (reading && !manual)) return;
  const id = ++revision;
  reading = true;
  if (manual) $('sync').textContent = 'Обновляем…';
  try {
    const q = $('search').value.trim().toLowerCase();
    if (!/^[\da-f-]{0,36}$/.test(q)) throw new Error('В ID допустимы только цифры, буквы A–F и дефисы.');
    const body = await api(token,'/test/dashboard?page='+page+'&q='+encodeURIComponent(q));
    if (revision !== id) return;
    if (!latest) formValues(body.faults);
    latest = body;
    $('login').hidden = true;
    $('console').hidden = $('nav').hidden = false;
    render();
    $('sync').textContent = 'Обновлено в '+new Date().toLocaleTimeString('ru-RU');
    if (manual) note('Данные обновлены.');
  } catch (e) {
    if (id!==revision) return;
    if (!latest) {
      token = '';
      note(e.message,true,'login-error');
    } else if (e.status===401 || e.status===403) location.reload();
    else {
      $('sync').textContent = 'Данные устарели';
      note(e.message,true);
    }
  } finally {
    if (revision===id) reading = false;
  }
}
async function act(command) {
  if (busy) return;
  revision++;
  busy = true;
  reading = false;
  $('console').inert = true;
  $('nav').inert = true;
  note('Выполняем команду…');
  try { await command(); }
  catch(e) {
    if (e.status === 401 || e.status === 403) {
      token = '';
      location.reload();
      return;
    }
    note(e.message,true);
  }
  finally {
    await sync();
    $('console').inert = $('nav').inert = false;
    busy = false;
  }
}
$('login').onsubmit = async ev=>{
  ev.preventDefault();
  if (reading) return;
  token = $('token').value.trim();
  $('token').value = '';
  if (!token) return note('Проверьте токен.',true,'login-error');
  $('login').querySelector('button').disabled = true;
  await sync();
  $('login').querySelector('button').disabled = false;
};
$('logout').onclick = async () => {
  revision++;
  token = '';
  await logout('operator');
  location.reload();
};
$('refresh').onclick = () => sync(true);
$('delivery').onchange = () => { $('hint').textContent = hints[$('delivery').value]; };
for (const button of document.querySelectorAll('[data-result]')) {
  button.onclick = () => act(async()=>{
    const status = button.dataset.result, delivery = $('delivery').value;
    const res = await api(token,'/test/payments/'+selected+'/status',{ status, delivery });
    note('Платёж '+res.payment.payment_id.slice(0,8)+' · '+labels[res.payment.status]+'. Проверьте уведомления ниже.');
    $('delivery').value = 'send';
    $('delivery').onchange();
  });
}

function tab(faults) {
  $('payments').hidden = faults;
  $('faults').hidden = !faults;
  $('payments-tab').setAttribute('aria-pressed',String(!faults));
  $('faults-tab').setAttribute('aria-pressed',String(faults));
  if (faults) formValues(latest.faults);
  note('');
}
$('payments-tab').onclick = () => tab(false);
$('faults-tab').onclick = () => tab(true);
function save(p, message) {
  return act(async()=>{
    formValues(await api(token,'/test/faults',p,'PUT'));
    note(message);
  });
}
$('reset').onclick = () => save(normal,'Сбои отключены.');
$('faults').onsubmit = ev=>{
  ev.preventDefault();
  save({ create_reply:$('create').value, lookup:$('lookup').value,
    after_batches:Number($('batches').value), retry_after_seconds:$('delay').value===''?null:Number($('delay').value),
    delivery_retry:$('retry').checked },'Профиль сохранён.');
};
$('search').oninput = () => {
  if (location.hash) history.replaceState(null, '', location.pathname);
  clearTimeout(searchTimer);
  page = 0;
  searchTimer = setTimeout(()=>{if (!busy) sync(true);},250);
};
$('prev').onclick = () => { if (page>0) {page--;sync(true);} };
$('next').onclick = () => { if (latest.has_more) {page++;sync(true);} };
token = saved('operator');
if (token) {
  $('login').querySelector('button').disabled = true;
  await sync();
  $('login').querySelector('button').disabled = false;
}
setInterval(()=>{if (latest && !document.hidden && !busy) sync();},3000);
document.addEventListener('visibilitychange',()=>{if (latest && !document.hidden && !busy) sync();});
