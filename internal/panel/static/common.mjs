import { sessionFetch } from './session.mjs';

export const $ = id => document.getElementById(id);
export function node(tag, text, cls) {
  const item = document.createElement(tag);
  if (text != null) item.textContent = text;
  if (cls) item.className = cls;
  return item;
}

const integer = new Intl.NumberFormat('ru-RU');
export function money(cents) {
  const value = BigInt(cents);
  return integer.format(value / 100n) + ',' + String(value % 100n).padStart(2,'0') + ' USD';
}
export const stamp = date => new Date(date).toLocaleString('ru-RU', {
  day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit', second: '2-digit',
});

export function note(message, error = false, target = 'message') {
  $(target).classList.toggle('error', error);
  $(target).textContent = message;
}

export async function api(token, path, body, method = 'POST', key) {
  const headers = { 'X-Demo-Token': token };
  if (key) headers['Idempotency-Key'] = key;
  if (body) headers['Content-Type'] = 'application/json';
  let response, result;
  try {
    response = await sessionFetch(path, {
      method: body ? method : 'GET', headers, body: JSON.stringify(body),
      redirect: 'error', mode: 'same-origin', credentials: 'omit', cache: 'no-store',
      signal: AbortSignal.timeout(body?.retry ? 18000 : 6000),
    });
    result = await response.json();
  } catch {
    throw new Error(body ? 'Ответ потерян. Проверьте состояние перед повтором.' :
      'Не удалось получить данные. Проверьте подключение.');
  }
  if (!response.ok) {
    const message = {
      401: 'Проверьте токен и войдите снова.', 403: 'Проверьте токен. Для этой роли нет доступа.',
      404: 'Объект не найден. Обновите список.', 409: 'Статус уже изменился. Обновите список.',
      422: 'Этот переход статуса недоступен.', 503: 'Сервис временно недоступен.',
    }[response.status] || 'Запрос не выполнен.';
    const error = new Error(message);
    error.status = response.status;
    error.code = result.error?.code;
    throw error;
  }
  return result;
}
