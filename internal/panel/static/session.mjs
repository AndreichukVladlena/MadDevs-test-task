// Only the temporary server-issued handle is stored. The original token stays in memory.
const key = role => 'demo.session.' + role;
const tickets = new Map();
const generations = new Map();
function read(name) {
  try { return sessionStorage.getItem(name); } catch { return null; }
}
function write(name, value) {
  try {
    if (value) sessionStorage.setItem(name, value);
    else sessionStorage.removeItem(name);
  } catch { /* The current page can still work in memory. */ }
}

export function saved(role) {
  if (!tickets.has(role)) tickets.set(role, read(key(role)));
  return tickets.get(role);
}

function forget(role) {
  tickets.set(role, null);
  generations.set(role, (generations.get(role) || 0) + 1);
  write(key(role), null);
}

export async function logout(role) {
  const id = saved(role);
  forget(role);
  if (!id) return;
  try {
    await fetch('/panel/session', {
      method:'DELETE', headers:{'X-Demo-Session':id}, credentials:'omit', mode:'same-origin',
      redirect:'error', keepalive:true, signal:AbortSignal.timeout(2500),
    });
  } catch { /* Local sign-out must also work offline. */ }
}

export async function sessionFetch(path, options) {
  const role = path.startsWith('/api/') ? 'buyer' : path.startsWith('/ops/') ? 'ops' : 'operator';
  const id = saved(role);
  const generation = generations.get(role);
  const headers = new Headers(options.headers);
  if (id) {
    headers.delete('X-Demo-Token');
    headers.set('X-Demo-Session', id);
  } else if (options.method === 'GET') {
    headers.set('X-Demo-Remember', '1');
  }
  const response = await fetch(path, {...options, headers});
  if (generations.get(role) !== generation) return response;
  const next = response.headers.get('X-Demo-Session');
  if (id && [401,403].includes(response.status)) forget(role);
  else if (response.ok && next) {
    tickets.set(role, next);
    write(key(role), next);
  }
  return response;
}

// Each origin keeps its own tab session. Only the public source port travels with a link.
const ownPort = location.port || (location.protocol === 'https:' ? '443' : '80');
function validPort(value) {
  return /^\d{1,5}$/.test(value) && +value > 0 && +value <= 65535 && +value !== +ownPort
    ? String(+value) : null;
}

const fixedPort = validPort(document.body.dataset.peerPort);
const portParam = 'peer-port';
const remembered = new Map();
const portKey = service => 'demo.port.' + service;
function knownPort(service) {
  return fixedPort || remembered.get(service) || validPort(read(portKey(service)));
}

function peerURL(path, port) {
  const target = new URL(path, location.origin);
  target.port = port;
  return target;
}

function rememberPort(service, port) {
  remembered.set(service, port);
  write(portKey(service), port);
  for (const link of document.querySelectorAll('a[data-peer-path]')) {
    link.href = peerURL(link.dataset.peerPath, port);
  }
}

function receivePort(service) {
  const address = new URL(location.href);
  if (!address.searchParams.has(portParam)) return;
  const port = validPort(address.searchParams.get(portParam));
  address.searchParams.delete(portParam);
  history.replaceState(history.state, '', address);
  if (!fixedPort && port) rememberPort(service, port);
}

const portCommand = service => 'docker compose port ' + service + ' 8080';
function enterPort(service) {
  const value = prompt('Введите порт из вывода ' + portCommand(service) + ' (цифры после двоеточия).',
    knownPort(service) || '');
  if (value === null) return null;
  const port = validPort(value.trim());
  if (!port) alert('Укажите другой порт от 1 до 65535.');
  return port;
}

function peerLink(label, path, service) {
  const a = document.createElement('a');
  a.textContent = label;
  const port = knownPort(service);
  a.href = port ? peerURL(path, port) : '#';
  if (fixedPort) return a;

  a.dataset.peerPath = path;
  a.addEventListener('click', event => {
    const known = knownPort(service);
    if (known && (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey)) return;
    event.preventDefault();
    const port = known || enterPort(service);
    if (!port) return;
    rememberPort(service, port);
    const target = peerURL(path, port);
    target.searchParams.set(portParam, ownPort);
    history.replaceState({...history.state, peerPortAttempt:port}, '');
    location.assign(target);
  });
  return a;
}

export function operatorLink(topup) {
  return peerLink(topup ? 'Открыть платёж у оператора' : 'Панель оператора',
    topup ? '/#topup=' + encodeURIComponent(topup) : '/', 'mock');
}

export function navigation(page) {
  const nav = document.createElement('nav');
  nav.className = 'sections';
  nav.setAttribute('aria-label','Разделы');
  const service = page === 'operator' ? 'shop' : 'mock';
  receivePort(service);
  const link = (label, path) => {
    if (page === 'operator') return peerLink(label, path, service);
    const a = document.createElement('a');
    a.textContent = label;
    a.href = path;
    return a;
  };
  if (page !== 'shop') nav.append(link('Магазин','/'));
  if (page !== 'operator') nav.append(operatorLink());
  if (page !== 'demo') nav.append(link('Панель тестирования','/demo'));
  if (!fixedPort) {
    const edit = document.createElement('button');
    edit.type = 'button';
    edit.className = 'peer-port-edit';
    edit.textContent = 'Изменить порт';
    edit.title = service === 'mock' ? 'Изменить порт панели оператора' : 'Изменить порт магазина';
    const note = document.createElement('small');
    note.className = 'peer-port-note';
    note.setAttribute('role', 'status');
    const attempted = validPort(history.state?.peerPortAttempt);
    if (attempted) {
      note.textContent = 'Если раздел не открылся на порту ' + attempted + ', проверьте ' +
        portCommand(service) + ' и нажмите «Изменить порт».';
    }
    edit.addEventListener('click', () => {
      const port = enterPort(service);
      if (!port) return;
      rememberPort(service, port);
      const state = {...history.state};
      delete state.peerPortAttempt;
      history.replaceState(state, '');
      note.textContent = 'Порт ' + port + ' сохранён. Откройте нужный раздел.';
    });
    nav.append(edit, note);
  }
  return nav;
}

// Revalidate after history navigation, including a sign-out on another page.
window.addEventListener('pageshow', event => { if (event.persisted) location.reload(); });
