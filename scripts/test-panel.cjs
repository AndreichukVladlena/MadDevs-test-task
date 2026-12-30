const { chromium } = require('playwright');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const { shop, mock, controller, buyer, ops } = JSON.parse(fs.readFileSync(0, 'utf8'));
const click = (p, name) => p.getByRole('button', {name, exact:true}).click();
const see = (p, text) => p.getByText(text).first().waitFor();

async function exercise(browser) {
  const errors = [];
  const [store, panel, demo] = await Promise.all([0,1,2].map(() => browser.newPage({locale:'ru-RU'})));
  for (const p of [store,panel,demo]) {
    p.setDefaultTimeout(9000);
    p.on('pageerror', e => { errors.push(e.name); console.error('page error',e.name); });
  }
  await store.goto(shop);
  await store.fill('#buyer-token',buyer);
  await click(store,'Войти');
  await store.locator('#topup-amount').waitFor();
  await panel.goto(mock);
  await panel.locator('header').getByText('Панель оператора', {exact:true}).waitFor();
  await panel.fill('#token',buyer);
  await click(panel,'Войти');
  await see(panel,/Проверьте токен/);
  await panel.fill('#token',controller);
  await click(panel,'Войти');
  await see(panel,'Платежей пока нет');
  await panel.getByRole('link',{name:'Панель тестирования'}).waitFor();
  await panel.reload();
  await see(panel,'Платежей пока нет');
  await store.reload();
  await store.locator('#topup-amount').waitFor();
  await store.getByRole('link',{name:'Панель тестирования'}).click();
  await store.locator('#orders').waitFor();
  await store.locator('#ops-token').waitFor();
  await store.getByRole('link',{name:'Магазин'}).click();
  await store.locator('#topup-amount').waitFor();
  await demo.goto(shop+'/demo');
  await demo.locator('header').getByText('Панель тестирования', {exact:true}).waitFor();
  await demo.fill('#ops-token',ops);
  await click(demo,'Войти');
  await demo.locator('#run').waitFor();

  async function topup(amount) {
    await store.fill('#topup-amount',amount);
    await click(store,'Пополнить');
    await panel.locator('[data-status="pending"]').first().click();
  }
  async function balance(amount) {
    await store.locator('.balance').filter({hasText:amount+',00 USD'}).waitFor();
  }
  async function createOrder(title, price) {
    await click(store,'+ Создать заказ');
    await store.getByLabel('Название заказа').fill(title);
    await store.getByLabel('Стоимость в USD').fill(price);
    await click(store,'Создать');
    await store.getByRole('dialog').waitFor({state:'hidden'});
  }
  await topup('50');
  // The disposable Compose project uses random host ports. Follow a pending
  // payment in the buyer's own tab, keeping the operator login independent.
  const pending = store.locator('.pending-help a');
  await pending.waitFor();
  const id = (await pending.locator('xpath=../..').getAttribute('id')).slice('topup-'.length);
  store.once('dialog', d=>d.accept(new URL(mock).port));
  await pending.click();
  await store.locator('#token').waitFor();
  assert.equal(new URL(store.url()).origin,mock);
  await store.fill('#token',controller);
  await click(store,'Войти');
  await store.locator('#tid').filter({hasText:id}).waitFor();
  assert.equal(await store.locator('#rows .payment').count(),1);
  store.on('dialog', d=>{ errors.push('unexpected port dialog'); return d.dismiss(); });
  await store.getByRole('link',{name:'Магазин'}).click();
  await pending.waitFor();
  await click(panel,'Подтвердить');
  await balance('50');
  await see(panel,/Автодоставка · Доставлено/);
  await click(panel,'Повторить');
  await see(panel,/HTTP 2/);
  await click(panel,'Новый ID');
  await see(panel,/Копия.*HTTP 2/);
  await topup('12');
  await click(panel,'Отклонить');
  await see(store,/Оператор отклонил/);
  await topup('50');
  await panel.selectOption('#delivery','hold');
  await click(panel,'Авторизовать');
  await panel.locator('[data-status="authorized"]').first().waitFor();
  await panel.selectOption('#delivery','drop');
  await click(panel,'Подтвердить');
  await panel.locator('[data-status="succeeded"]').nth(1).waitFor();
  await balance('50');
  await demo.fill('#race-token',buyer);
  await click(demo,'Проверить заказы');
  await demo.locator('#orders').waitFor();
  await demo.reload();
  await demo.locator('#run').waitFor();
  await see(demo,/Баланс 50,00 USD/);
  const choices = demo.locator('#order-list input[type=checkbox]');
  const selectedOrders = () => demo.locator('#order-list label:has(input:checked) small').allTextContents();
  const selected = await selectedOrders();
  assert.equal(selected.length,2);
  await createOrder('Книга','7.50');
  assert.equal(await choices.count(),2);
  for (const width of [320,375,768,1440]) {
    for (const p of [panel,demo]) {
      await p.setViewportSize({width,height:860});
      assert(await p.evaluate(()=>document.documentElement.scrollWidth <= innerWidth), 'horizontal overflow '+width);
    }
  }
  // A second tab only sees the completed run when the user refreshes reports.
  await store.getByRole('link',{name:'Панель тестирования'}).click();
  await see(store,/Баланс 50,00 USD/);
  await store.fill('#ops-token',ops);
  await click(store,'Войти');
  await store.locator('#run').waitFor();
  const buyerReads = [];
  const trackBuyerRead = r => {
    if (r.method()==='GET' && new URL(r.url()).pathname==='/api/me') buyerReads.push(r);
  };
  demo.on('request',trackBuyerRead);
  await click(demo,'Запустить сверку');
  await see(demo,/Восстановлено 1/);
  await see(demo,'Завершена');
  await see(demo,/Баланс 100,00 USD/);
  await demo.getByLabel(/Книга/).waitFor();
  assert.equal(await choices.count(),3);
  assert.deepEqual(await selectedOrders(),selected);
  assert.equal(buyerReads.length,1);
  await click(store.locator('#ops'),'Обновить');
  await see(store,/Восстановлено 1/);
  await see(store,/Баланс 100,00 USD/);
  await store.getByLabel(/Книга/).waitFor();
  await store.getByRole('link',{name:'Магазин'}).click();
  console.log('OK восстановление в текущей вкладке и обновление отчёта в соседней');
  await balance('100');
  await click(panel.locator('.event').filter({hasText:'Подтверждён'}),'Отправить сейчас');
  await see(panel,/HTTP 2/);
  await click(demo,'Запустить сверку');
  await demo.locator('#runs > :first-child').getByText(/Восстановлено 0/).waitFor();
  await demo.locator('#runs > :first-child').getByText('Завершена').waitFor();
  await click(demo.locator('#ops'),'Обновить');
  await demo.waitForFunction(()=>!document.getElementById('refresh').disabled);
  assert.equal(buyerReads.length,1);
  demo.off('request',trackBuyerRead);
  await click(panel.locator('.event').filter({hasText:'Авторизован'}),'Отправить сейчас');
  await panel.locator('.event').filter({hasText:'Авторизован'}).getByText(/HTTP 2/).waitFor();
  await click(panel,'Сбои');
  await panel.selectOption('#lookup','limited');
  await click(panel,'Применить');
  await see(panel,/Профиль сохранён/);
  await click(panel,'Сбросить');
  await see(panel,/Сбои отключены/);
  await click(demo,'Оплатить одновременно');
  await see(demo,/HTTP 409/);
  await see(demo,/HTTP 200/);
  await click(store,'Обновить');
  await see(store,/Обновлено в|Данные обновлены/);
  await balance('20');
  await see(demo,/Баланс 20,00 USD/);
  const pay = demo.locator('#pay');
  assert(await pay.isDisabled());
  await store.setViewportSize({width:320,height:820});
  await createOrder('Наушники','12,50');
  await createOrder('Наушники','12.50');
  await click(demo,'Обновить заказы');
  await choices.nth(3).waitFor();
  assert.equal(await choices.count(),4);
  for (const box of await choices.all()) if (await box.isChecked()) await box.uncheck();
  await demo.getByLabel(/Книга/).check();
  await choices.nth(0).check();
  assert(await pay.isDisabled()); // ровно на оба
  await demo.getByLabel(/Книга/).uncheck();
  await choices.nth(3).check();
  assert(await pay.isDisabled()); // на старый заказ денег нет
  await choices.nth(3).uncheck();
  await choices.nth(1).check();
  await see(demo,/25,00 USD/);
  await see(demo,/12,50 USD.*7,50 USD/);
  await demo.setViewportSize({width:320,height:820});
  assert(await demo.evaluate(()=>document.documentElement.scrollWidth <= innerWidth));
  await click(demo,'Оплатить одновременно');
  await see(demo,/Баланс 7,50 USD/);
  await see(demo,/HTTP 409/);
  await see(demo,/HTTP 200/);
  await click(store,'Обновить');
  await store.locator('.balance').filter({hasText:'7,50 USD'}).waitFor();
  assert.equal(await panel.getByText('Наушники').count(),0);
  console.log('OK новая пара, сумма и остаток без сброса');
  await createOrder('Конверт','0,01');
  await click(demo,'Обновить заказы');
  await demo.locator('#order-list input:checked').uncheck();
  await demo.getByLabel(/Конверт/).check();
  await demo.getByLabel(/Книга/).check();
  await see(demo,/7,50 USD.*0,00 USD/);
  const transfers = [];
  demo.on('request', r => { if (r.method()==='POST') transfers.push(r.url()); });
  await click(store.locator('li.operation').filter({hasText:'Книга'}),'Оплатить');
  await balance('0');
  await click(demo,'Оплатить одновременно');
  await see(demo,/Оплата не отправлена/);
  await see(demo,/Баланс 0,00 USD/);
  assert.deepEqual(transfers,[]);
  console.log('OK оплата нового заказа в магазине, отмена отправки по устаревшему балансу');
  await click(panel,'Платежи');
  await panel.fill('#search','fff-x');
  await see(panel,/В ID допустимы/);
  await panel.fill('#search','');
  await see(panel,'Данные обновлены.');
  await click(demo,'Выйти');
  await demo.locator('#race-token').waitFor();
  await demo.locator('#ops-token').waitFor();
  await click(panel,'Выйти');
  await panel.locator('#token').waitFor();
  assert.equal(await panel.locator('#token').inputValue(),'');
  assert.deepEqual(errors,[]);
  console.log('OK вход, статусы, повторы, потеря, сверка, поздняя доставка, сбои и две покупки');
}
(async()=>{
  const b = await chromium.launch({channel:'chrome'});
  try { await exercise(b); } finally { await b.close(); }
})().catch(err=>{console.error(err.message); process.exitCode=1;});
