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

// Preserve localhost vs 127.0.0.1 so each origin retains its own tab session.
const remote = document.body.dataset.peerPort;
const valid = port => /^\d{1,5}$/.test(port) && +port > 0 && +port < 65536 && +port !== +location.port;
function peerLink(label, path, service) {
  const a = document.createElement('a');
  a.textContent = label;
  const storage = 'demo.port.' + service;
  const url = port => {
    const target = new URL(path, location.origin);
    target.port = port;
    return target.href;
  };
  if (valid(remote)) a.href = url(remote);
  else {
    // A dynamically assigned Docker port isn't known inside the containers.
    a.href = '#';
    a.addEventListener('click', event => {
      event.preventDefault();
      const port = prompt('Введите порт из вывода docker compose port ' + service + ' 8080 (цифры после двоеточия).', read(storage) || '');
      if (port == null) return;
      if (!valid(port.trim())) return alert('Укажите другой порт от 1 до 65535.');
      write(storage, port.trim());
      location.assign(url(port.trim()));
    });
  }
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
  const link = (label, path) => {
    if (page === 'operator') return peerLink(label, path, 'shop');
    const a = document.createElement('a');
    a.textContent = label;
    a.href = path;
    return a;
  };
  if (page !== 'shop') nav.append(link('Магазин','/'));
  if (page !== 'operator') nav.append(operatorLink());
  if (page !== 'demo') nav.append(link('Панель тестирования','/demo'));
  return nav;
}

// Revalidate after history navigation, including a sign-out on another page.
window.addEventListener('pageshow', event => { if (event.persisted) location.reload(); });
