const assert = require('node:assert/strict');
const fs = require('node:fs');
const { chromium } = require('playwright');

const settings = JSON.parse(fs.readFileSync(0, 'utf8'));
const localhost = origin => {
  const url = new URL(origin);
  url.hostname = 'localhost';
  return url.origin;
};
const shop = localhost(settings.shop);
const mock = localhost(settings.mock);
const alternate = localhost(settings.alternate_mock);
const nav = page => page.getByRole('navigation', {name:'Разделы'});
const link = (page, name) => nav(page).getByRole('link', {name, exact:true});
const edit = page => nav(page).getByRole('button', {name:'Изменить порт'});
const operator = 'Панель оператора';
const demo = 'Панель тестирования';
const store = 'Магазин';
const click = (page, name) => page.getByRole('button', {name, exact:true}).click();

async function signIn(page, field, token, ready) {
  await page.fill(field, token);
  await click(page, 'Войти');
  await page.locator(ready).waitFor();
}

async function go(page, name, url, ready) {
  await link(page, name).click();
  await page.waitForURL(url);
  await page.locator(ready).waitFor();
  assert(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
}

async function dynamic(browser) {
  const page = await browser.newPage({viewport:{width:320,height:820}});
  page.setDefaultTimeout(9000);
  const dialogs = [];
  const answers = [];
  const errors = [];
  const navigations = [];
  page.on('request', request => {
    if (request.isNavigationRequest()) navigations.push(request.allHeaders());
  });
  page.on('pageerror', error => errors.push(error.message));
  page.on('dialog', async dialog => {
    dialogs.push(dialog.type());
    if (dialog.type() === 'prompt' && answers.length) await dialog.accept(answers.shift());
    else if (dialog.type() === 'alert') await dialog.accept();
    else await dialog.dismiss();
  });

  await page.goto(shop);
  await signIn(page, '#buyer-token', settings.buyer, '#topup-amount');
  for (const bad of [new URL(shop).port, '65536', 'http://localhost:9000']) {
    answers.push(bad);
    await link(page, operator).click();
    assert.equal(page.url(), shop + '/');
  }
  assert.deepEqual(dialogs.splice(0), ['prompt','alert','prompt','alert','prompt','alert']);

  await page.fill('#topup-amount', '50');
  await click(page, 'Пополнить');
  const pending = page.locator('.pending-help a');
  await pending.waitFor();
  const id = (await pending.locator('xpath=../..').getAttribute('id')).slice('topup-'.length);
  answers.push(new URL(mock).port);
  await pending.click();
  await page.waitForURL(mock + '/#topup=' + id);
  await page.locator('#token').waitFor();
  assert.equal(await page.locator('#token').inputValue(), '');
  await signIn(page, '#token', settings.controller, '#tid');
  assert.equal(await page.locator('#tid').textContent(), id);

  await go(page, demo, shop + '/demo', '#ops-token');
  await signIn(page, '#ops-token', settings.ops, '#run');
  await go(page, operator, mock + '/', '#rows .payment');
  for (let trip = 0; trip < 3; trip++) {
    await go(page, store, shop + '/', '#topup-amount');
    await go(page, demo, shop + '/demo', '#run');
    await go(page, operator, mock + '/', '#rows .payment');
  }
  assert.deepEqual(dialogs.splice(0), ['prompt']);

  await go(page, store, shop + '/', '#topup-amount');
  const operatorDocument = url => url.origin === mock && url.pathname === '/';
  await page.route(operatorDocument, route => route.abort('connectionrefused'));
  const failed = page.waitForEvent('requestfailed', request => request.isNavigationRequest());
  await link(page, operator).click();
  await failed;
  await page.goBack();
  await page.waitForURL(shop + '/');
  await nav(page).getByText(/Если раздел не открылся/).waitFor();
  await page.unroute(operatorDocument);

  answers.push(new URL(alternate).port);
  await edit(page).click();
  await nav(page).getByText(/сохранён/).waitFor();
  assert.equal(await link(page, operator).getAttribute('href'), alternate + '/');
  await go(page, operator, alternate + '/', '#token');
  assert.equal(await page.locator('#token').inputValue(), '');
  await go(page, store, shop + '/', '#topup-amount');
  await go(page, operator, alternate + '/', '#token');
  assert.deepEqual(dialogs, ['prompt']);
  assert.deepEqual(answers, []);
  assert.deepEqual(errors, []);
  for (const headers of await Promise.all(navigations)) {
    for (const name of ['x-demo-token', 'x-demo-session', 'cookie', 'referer']) assert.equal(headers[name], undefined);
  }
  await page.close();
  console.log('OK Chrome 320 px: прямой платёж, переходы без повторного ввода, ошибка и смена порта, сессии трёх ролей');
}

async function fixed(browser) {
  const page = await browser.newPage();
  const useFixedPort = (origin, peer) => page.route(origin + '/', async route => {
    const response = await route.fetch();
    const body = (await response.text()).replace('data-peer-port="0"', 'data-peer-port="' + new URL(peer).port + '"');
    await route.fulfill({response, body});
  });
  // Supply fixed peer metadata while keeping the disposable stand on dynamic host ports.
  await useFixedPort(shop, mock);
  await useFixedPort(mock, shop);
  await page.goto(shop);
  assert.equal(await link(page, operator).getAttribute('href'), mock + '/');
  assert.equal(await edit(page).count(), 0);
  await go(page, operator, mock + '/', '#token');
  assert.equal(await edit(page).count(), 0);
  await go(page, store, shop + '/', '#buyer-token');
  await page.close();
  console.log('OK Chrome: настроенные фиксированные порты работают как прямые ссылки');
}

(async () => {
  const browser = await chromium.launch({channel:'chrome'});
  try {
    await dynamic(browser);
    await fixed(browser);
  } finally {
    await browser.close();
  }
})().catch(error => {
  console.error(error);
  process.exitCode = 1;
});
