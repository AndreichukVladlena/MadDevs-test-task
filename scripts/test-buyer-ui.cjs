// Run through test-buyer-ui.py on its disposable Compose project only.
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { chromium } = require("playwright");
const { shop, mock, buyer, controller, ops } = JSON.parse(fs.readFileSync(0, "utf8"));

async function api(url, token, body, extraHeaders = {}) {
  const response = await fetch(url, {
    method: body ? "POST" : "GET",
    headers: { "X-Demo-Token": token, "Content-Type": "application/json", ...extraHeaders },
    body: JSON.stringify(body), signal: AbortSignal.timeout(6000),
  });
  assert(response.ok, url + " HTTP " + response.status);
  return response.json();
}

const me = () => api(shop + "/api/me", buyer);
const confirm = (id, status, delivery) =>
  api(mock + "/test/payments/" + id + "/status", controller, { status, delivery });

async function exercise(browser) {
  const page = await browser.newPage({ viewport: { width: 1440, height: 900 }, locale: "ru-RU" });
  page.setDefaultTimeout(7500);
  const errors = [], posts = [];
  page.on("pageerror", e => errors.push(e.name));
  page.on("request", r => {
    const url = new URL(r.url());
    if (url.origin !== shop || /^\/(ops|test)\//.test(url.pathname)) errors.push("unexpected route");
    if (r.method() === "POST") {
      posts.push([url.pathname, r.headers()["idempotency-key"], r.postData()]);
    }
  });
  const button = name => page.getByRole("button", { name, exact: true });
  const amount = page.locator("#topup-amount");
  const token = page.locator("#buyer-token");
  const topup = button("Пополнить");
  const retry = button("Повторить запрос");
  const notice = text => page.locator(".notice").filter({ hasText: text }).waitFor();
  const updated = () => page.locator(".refresh[aria-disabled=false]").waitFor();
  const balance = value => page.locator(".balance").filter({ hasText: new RegExp("^" + value + ",00 USD$") }).waitFor();
  const submit = async value => {
    await amount.fill(value);
    await topup.click();
  };
  async function login() {
    await token.fill(buyer);
    await token.press("Enter");
    await amount.waitFor();
    assert.equal(await token.inputValue(), "");
    assert(!await page.evaluate(secret => [localStorage, sessionStorage].some(store =>
      JSON.stringify(store).includes(secret)), buyer));
  }
  async function screenshot(name) {
    if (process.env.UI_SCREENSHOTS) {
      await page.screenshot({path: path.join(process.env.UI_SCREENSHOTS, name + ".png"), fullPage: true});
    }
  }
  async function width(w) {
    await page.setViewportSize({ width: w, height: w < 600 ? 812 : 900 });
    await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
    assert(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), "overflow " + w);
  }
  async function loseResponse(url, code) {
    await page.route(url, async route => {
      const result = await route.fetch();
      if (result.status() !== code) errors.push("unexpected original status " + result.status());
      await route.abort("connectionreset");
    }, { times: 1 });
  }
  async function replay() {
    const original = posts.at(-1);
    const count = posts.length;
    await page.reload();
    await amount.waitFor();
    assert.equal(await token.isVisible(), false);
    await retry.waitFor();
    assert.equal(posts.length, count);
    assert.equal(await topup.getAttribute("aria-disabled"), "true");
    await retry.click();
    await retry.waitFor({state:"hidden"});
    await updated();
    assert.equal(posts.length, count + 1);
    assert.deepEqual(posts.at(-1), original);
  }

  const operatorPage = await fetch(mock + "/");
  assert.equal(operatorPage.status, 200);
  assert.match(await operatorPage.text(), /Панель оператора/);
  for (const resource of ["/assets/app.mjs", "/assets/client.mjs", "/assets/style.css"]) {
    const absent = await fetch(mock + resource);
    assert.equal(absent.status, 404);
    assert.equal((await absent.json()).error.code, "not_found");
  }
  await page.goto(shop);
  await token.waitFor();
  await screenshot("login");
  await token.fill("invalid");
  await button("Войти").click();
  await notice("Токен не принят");
  await login();
  await balance("0");
  assert.equal(await page.getByRole("link", {name:"Панель тестирования"}).getAttribute("href"), "/demo");
  await page.reload();
  await balance("0");
  assert.equal(await button("Оплатить").count(), 2);
  const refreshed = page.waitForResponse(r => r.url() === shop + "/api/me");
  await button("Обновить").click();
  assert.equal((await refreshed).status(), 200);
  await page.getByText(/Обновлено в/).waitFor();
  await screenshot("start");
  for (const value of ["", "0", "-1", "1,005", "1000000.01"]) {
    await submit(value);
    await notice("Введите сумму");
  }
  assert.equal(posts.length, 0);
  for (const w of [320, 375, 768, 1440]) await width(w);
  console.log("OK вход, запрет доступа, границы суммы, адаптивность");

  await submit("100");
  await page.getByText("Ожидает подтверждения", {exact:true}).waitFor();
  await page.locator(".notice a").filter({hasText:"Перейти к подтверждению"}).waitFor();
  await page.locator(".pending-help").filter({hasText:"Подтвердить"}).waitFor();
  await updated();
  // Repeat after the response, when an in-flight lock alone no longer helps.
  await topup.evaluate(b => b.click());
  assert.equal(await amount.inputValue(), "");
  assert.equal(posts.length, 1);
  const [first] = (await me()).topups;
  await amount.fill("12,34");
  await page.locator(".operation-details summary").last().click();
  await amount.focus();
  await page.waitForResponse(r => r.url() === shop + "/api/me");
  assert(await amount.evaluate(el => document.activeElement === el));
  assert.equal(await amount.inputValue(), "12,34");
  await confirm(first.payment_id, "succeeded", "send");
  await balance("100");
  assert.equal(await page.locator(".pending-help:visible, .notice a").count(), 0);
  assert.equal((await me()).topups.length, 1);
  assert(await page.locator("[id^=topup-].operation details").first().evaluate(el => el.open));
  await page.locator("[id^=topup-].operation summary").first().click();
  await button("Оплатить").first().click();
  await balance("20");
  await updated();
  assert.equal(await button("Оплачено").count(), 1);
  assert.deepEqual((await me()).movements.map(m => m.amount_cents), ["-8000", "10000"]);
  await screenshot("paid");
  await width(375);
  await screenshot("phone");
  for (const link of await page.locator(".movement-links a").all()) {
    await link.click();
    assert(await page.locator(".operation:target").isVisible());
  }
  console.log("OK AC01 пополнение, защита от повтора, фокус, оплата и ссылки истории");

  await width(1280);
  await submit("12,34");
  await page.getByText("Ожидает подтверждения", {exact:true}).waitFor();
  const [rejected] = (await me()).topups;
  assert.equal(rejected.amount_cents, "1234");
  await confirm(rejected.payment_id, "failed", "send");
  await page.getByText("Отклонено", {exact:true}).waitFor();
  await notice("Оператор отклонил");
  assert.equal((await me()).balance_cents, "2000");

  await loseResponse(shop + "/api/orders/*/pay", 409);
  await button("Оплатить").click();
  await retry.waitFor();
  await screenshot("retry");
  // Credit from another client before the original buyer retries the lost refusal.
  const extra = await api(shop + "/api/topups", buyer, {amount:"100",currency:"USD"},
                          {"Idempotency-Key":crypto.randomUUID()});
  await confirm(extra.payment_id, "succeeded", "send");
  await replay();
  await notice("Недостаточно средств");
  await balance("120");
  await button("Оплатить").click();
  await balance("40");
  assert.notEqual(posts.at(-2)[1], posts.at(-1)[1]);
  console.log("OK AC02 отказ оператора, AC15 потерянный 409 и исходный ключ после входа");

  await loseResponse(shop + "/api/topups", 201);
  await submit("50");
  await retry.waitFor();
  await replay();
  const snapshot = await me();
  assert.equal(snapshot.topups.length, 4);
  const { event_id } = await confirm(snapshot.topups[0].payment_id, "succeeded", "hold");
  await api(shop + "/ops/reconciliations", ops, {});
  await balance("90");
  await page.locator(".badge").filter({hasText:"Восстановлено сверкой"}).waitFor();
  await notice("Сверка восстановила");
  const movements = (await me()).movements;
  assert.equal(movements.length, 5);
  assert.equal(movements[0].source, "reconciliation");
  await api(mock + "/test/events/" + event_id + "/deliver", controller, {new_event_id:false, retry:false});
  await page.route(shop + "/api/me", route => route.abort(), {times:1});
  await button("Обновить").click();
  await page.getByText(/Данные устарели/).waitFor();
  await balance("90");
  await button("Обновить").click();
  await page.getByText(/Данные устарели/).waitFor({state:"hidden"});
  assert.deepEqual((await me()).movements, movements);
  await screenshot("restored");
  await width(320);
  await page.locator(".operation summary").first().click();
  await width(320);
  await screenshot("small");
  const openOrder = button("+ Создать заказ");
  const dialog = page.getByRole("dialog", {name:"Создать заказ"});
  const name = dialog.getByLabel("Название заказа");
  const price = dialog.getByLabel("Стоимость в USD");
  const focused = async field => assert(await field.evaluate(e => e === document.activeElement));
  const count = posts.length;
  await openOrder.click();
  await focused(name);
  await name.fill("Отмена");
  await button("Отмена").click();
  await focused(openOrder);
  await openOrder.click();
  assert.equal(await name.inputValue(), "");
  await page.keyboard.press("Escape");
  await focused(openOrder);
  await openOrder.click();
  await width(320);
  await screenshot("order");
  await price.fill("1");
  for (const value of ["   ", "\u200B\u200D", "\u0301", "\u2800\u3164"]) {
    await name.fill(value);
    await button("Создать").click();
    await focused(name);
    await dialog.getByRole("alert").filter({hasText:/название/i}).waitFor();
  }
  const title = "<img src=x onerror=alert(1)>" + "Я".repeat(90);
  await name.fill(title);
  for (const value of ["", "0", "1.005", "1e2", "1000000.01"]) {
    await price.fill(value);
    await button("Создать").click();
    await focused(price);
    assert.equal(await price.getAttribute("aria-invalid"), "true");
  }
  assert.equal(posts.length, count);
  await price.fill("80,00");
  await button("Создать").dblclick();
  await dialog.waitFor({state:"hidden"});
  await updated();
  assert.equal(posts.length, count + 1);
  const created = (await me()).orders[0];
  const row = page.locator("#order-" + created.order_id);
  await row.getByText(title, {exact:true}).waitFor();
  assert.equal(await row.locator("img").count(), 0);
  await row.getByText("Не оплачен", {exact:true}).waitFor();
  await row.getByText("80,00 USD", {exact:true}).waitFor();
  await row.getByText("Заказ № " + created.number).waitFor();
  assert(await row.getByRole("button", {name:"Оплатить"}).isEnabled());
  await width(320);
  await screenshot("order-created");
  await loseResponse(shop + "/api/orders", 201);
  await openOrder.click();
  await name.fill(title);
  await price.fill("80.00");
  await price.press("Enter");
  await retry.waitFor();
  await replay();
  const finalOrders = (await me()).orders;
  assert.equal(finalOrders.length, 4);
  assert.equal(finalOrders[0].name, created.name);
  assert.notEqual(finalOrders[0].number, created.number);
  assert.notEqual(finalOrders[0].order_id, created.order_id);
  await row.waitFor();
  await balance("90");
  console.log("OK диалог, отмена, Escape, ошибки, фокус, два одинаковых заказа и потеря ответа");

  await button("Выйти").click();
  await token.waitFor();
  assert.equal(await page.locator(".operation").count(), 0);
  assert.equal(await token.inputValue(), "");
  assert.deepEqual(errors, []);
  console.log("OK потеря ответа пополнения, сверка, поздняя доставка, устаревшие данные и выход");
}

(async () => {
  const browser = await chromium.launch({channel: "chrome", headless: true});
  console.log("Chrome", browser.version());
  try { await exercise(browser); }
  finally { await browser.close(); }
})().catch(err => { console.error(err.message); process.exitCode = 1; });
