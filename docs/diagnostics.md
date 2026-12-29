# Диагностика локального стенда

Ниже маршрут [AC03](acceptance-criteria.md#ac03-потеря-уведомления-и-повторная-сверка) от подтверждения у оператора до движения и отчёта сверки. Для обычного запуска и проверки штатного пути см. [README](../README.md) и [AC01 в протоколе](reports/stage11/protocol.md#ac01-штатный-путь-без-сверки).

## 1. Поднять чистый стенд

Из корня репозитория запустите отдельную оболочку командой `sh` и выполняйте блоки в ней по очереди. Нужны [зависимости стенда](runtime.md), curl, Python 3.9+ и стандартные утилиты `sed`, `grep` и `cmp`. Скрипт создаёт собственный проект и файл настроек. При выходе из оболочки удалятся этот временный проект Compose, его том, собранные для него образы и каталог с отдельным `.env`. Данные AC01 сохранятся.

```sh
set +x
set -eu
lab=$(mktemp -d)
repo=$(pwd)
export COMPOSE_PROJECT_NAME="ac03_$(python3 -c 'import uuid; print(uuid.uuid4().hex)')"
unset POSTGRES_PASSWORD SHOP_DB_PASSWORD MOCK_DB_PASSWORD \
    SHOP_BUYER_TOKEN SHOP_OPS_TOKEN MOCK_SERVICE_TOKEN MOCK_TEST_TOKEN \
    MOCK_WEBHOOK_SECRET MOCK_WEBHOOK_URL SHOP_RECONCILE_INTERVAL \
    SHOP_RECONCILE_BATCH_SIZE SHOP_RECONCILE_PARALLELISM SHOP_RECONCILE_CYCLE_TIMEOUT
export SHOP_PORT=0 MOCK_PORT=0 MOCK_TEST_MODE=true SHOP_RECONCILE_AUTO=false
dc() {
    docker compose -f compose.yaml --env-file "$lab/.env" -p "$COMPOSE_PROJECT_NAME" "$@"
}
trap 'dc down -v --rmi local && rm -r "$lab"' EXIT
trap 'exit 1' HUP INT TERM
(cd "$lab" && sh "$repo/scripts/init-env.sh")
dc up --build --wait --wait-timeout 120 || {
    rc=$?
    dc ps -a >&2 || true
    exit "$rc"
}
shop="http://$(dc port shop 8080)"
mock="http://$(dc port mock 8080)"
me="$shop/api/me"
runs="$shop/ops/reconciliations"

api() {
    token_name=$1
    shift
    sed -n "s/^${token_name}=/X-Demo-Token: /p" "$lab/.env" |
        curl --noproxy '*' -fsS --max-time 5 -H @- -H 'Content-Type: application/json' "$@"
}
field() {
    python3 -c 'import json, sys; print(json.load(sys.stdin)[sys.argv[1]])' "$1"
}
wait_field() {
    expected=$1
    waiting=$2
    shift 2
    deadline=$(($(date +%s) + 30))
    while :; do
        response=$(api "$@") || return 1
        status=$(printf '%s' "$response" | field status) || return 1
        [ "$status" = "$expected" ] && return 0
        if [ "$status" != "$waiting" ] || [ "$(date +%s)" -ge "$deadline" ]; then
            printf 'Ожидался статус %s. Последний ответ: %s\n' "$expected" "$response" >&2
            return 1
        fi
        sleep 1
    done
}
api SHOP_BUYER_TOKEN "$me" | python3 -m json.tool
```

На новом томе у покупателя `balance_cents="0"`, два неоплаченных заказа по $80 и пустая история. Токен покупателя читает его данные и создаёт пополнения. Сервисный токен запрашивает платежи у мока, токен контроллера задаёт исход и доставку, токен диагноста запускает сверку и читает её отчёты. Храните токены в `.env` и передавайте через стандартный ввод. [Контракты и коды доступа](api-contracts.md#управление-стендом).

## 2. Получить $50 при двух подтверждённых платежах

```sh
topup50() {
    api SHOP_BUYER_TOKEN -H "Idempotency-Key: $1" \
        -d '{"amount":"50","currency":"USD"}' "$shop/api/topups"
}
confirm() {
    api MOCK_TEST_TOKEN -d '{"status":"succeeded","delivery":"'"$2"'"}' \
        "$mock/test/payments/$1/status"
}
key1=$(python3 -c 'import uuid; print(uuid.uuid4())')
key2=$(python3 -c 'import uuid; print(uuid.uuid4())')
first=$(topup50 "$key1")
second=$(topup50 "$key2")
topup1=$(printf '%s' "$first" | field topup_id)
topup2=$(printf '%s' "$second" | field topup_id)
payment1=$(printf '%s' "$first" | field payment_id)
payment2=$(printf '%s' "$second" | field payment_id)
event1=$(confirm "$payment1" send | field event_id)
event2=$(confirm "$payment2" drop | field event_id)
api MOCK_SERVICE_TOKEN -d '{"topup_ids":["'"$topup1"'","'"$topup2"'"]}' \
    "$mock/payments/lookup" | python3 -m json.tool
wait_field credited pending SHOP_BUYER_TOKEN "$shop/api/topups/$topup1"
api SHOP_BUYER_TOKEN "$me" | python3 -m json.tool
```

В `payments/lookup` оба `payment_id` соответствуют своим `topup_id`, оба платежа имеют `status="succeeded"`, `amount_cents="5000"`, `absent=[]`. У магазина остаток `"5000"`. Первое пополнение `credited` и имеет одно движение с источником `webhook`. Второе остаётся `pending`, без движения и `run_id`. Порядок элементов в ответе оператора может отличаться от порядка проверяемых ссылок.

Доставка и зачисление идут асинхронно. На проверку состояния отведено 30 с с опросом раз в секунду и лимитом 5 с на HTTP-запрос. Повторяйте чтение до результата. При потере ответа создания сохраните исходный ключ и [повторите ту же попытку](api-contracts.md#как-повторять-команды).

На своём стенде прочитайте состояние доставки в контейнере БД. Запрос идёт под ролью `mock_app` внутри транзакции только для чтения.

```sh
dc exec -T db psql -X -U postgres -d payments -v ON_ERROR_STOP=1 \
    -v event1="$event1" -v event2="$event2" <<'SQL'
BEGIN READ ONLY;
SET LOCAL ROLE mock_app;
SELECT payment_id, event_id, mode, delivery_state, tries, stop_reason
FROM mock.mock_events
WHERE event_id IN (:'event1', :'event2')
ORDER BY mode DESC;
COMMIT;
SQL
```

Ожидаются `send / delivered / 1` и `drop / dropped / 0` с причиной `drop` у второго. Если первый ещё `waiting`, перечитайте после подтверждения доставки асинхронным отправителем. `event2` связывает платёж с сохранённым у оператора уведомлением, которое он пропустил.

## 3. Найти восстановление и проверить повтор

```sh
start_run() {
    api SHOP_OPS_TOKEN -d '{}' "$runs" | field run_id
}
run_id=$(start_run)
wait_field success running SHOP_OPS_TOKEN "$runs/$run_id"
api SHOP_BUYER_TOKEN "$shop/api/topups/$topup2" | python3 -m json.tool
api SHOP_BUYER_TOKEN "$me" > "$lab/after.json"
python3 -m json.tool "$lab/after.json"
recovery_id=$(python3 -c '
import json, sys
movements = json.load(sys.stdin)["movements"]
[credit] = [m for m in movements if m["payment_id"] == sys.argv[1]]
print(credit["run_id"])
' "$payment2" < "$lab/after.json")
[ "$recovery_id" = "$run_id" ]
api SHOP_OPS_TOKEN "$runs/$recovery_id" > "$lab/first-run.json"
python3 -m json.tool "$lab/first-run.json"
```

В снимке остаток `"10000"` и ровно два движения по `"5000"`. Первое осталось `webhook`. Второе пополнение стало `credited`. У него и у его движения источник `reconciliation` и один `run_id`. Найдите этот запуск в отчёте. У него `trigger="manual"`, `status="success"`, `planned=1`, `checked=1`, `recovered=1`, `problematic=0`, `unprocessed=0`. Его единственный элемент `recoveries` совпадает со вторым зачислением по `topup_id`, `payment_id`, `movement_id` и сумме.

```sh
repeat_id=$(start_run)
[ "$repeat_id" != "$run_id" ]
wait_field success running SHOP_OPS_TOKEN "$runs/$repeat_id"
api SHOP_OPS_TOKEN "$runs/$repeat_id" | python3 -m json.tool
api SHOP_OPS_TOKEN "$runs/$run_id" > "$lab/first-run-again.json"
api SHOP_BUYER_TOKEN "$me" > "$lab/after-repeat.json"
cmp "$lab/after.json" "$lab/after-repeat.json"
cmp "$lab/first-run.json" "$lab/first-run-again.json"
dc logs --no-color shop | grep -F "$payment1"
dc logs --no-color shop | grep -F "$run_id"
```

В проверенном прогоне повтор дал `planned=checked=recovered=0` и `recoveries=[]`. Обе команды `cmp` завершились с кодом 0. Повтор добавил запись о новом запуске, сохранив движения и отчёт первого запуска. В логах магазина видны обработка первого `payment_id` и попытка поиска по `run_id`. После проверки выполните `exit`.

## Первые действия при сбое

В AC03 команда `dc` обращается к временному проекту. При ошибке запуска блок выше выводит состояние контейнеров до удаления проекта. Для постоянного стенда из [README](../README.md#локальный-запуск-и-ac01) используйте `docker compose` вместо `dc` в той же оболочке, где задали имя проекта.

| Симптом | Что проверить |
| --- | --- |
| Стенд запустился частично | `dc ps -a`, затем `/healthz` и `/readyz` обоих процессов. При 503 проверьте готовность БД и код выхода мигратора. [Запуск и настройки](runtime.md#настройки-и-данные). |
| Не видно ссылок на панели или панель вернула 404 | Проверьте `MOCK_TEST_MODE=true` у обоих сервисов. Используйте [обновление с сохранением данных](runtime.md#обновление-существующего-стенда). При случайных портах возьмите актуальные адреса через `docker compose port shop 8080` и `docker compose port mock 8080` в той же оболочке. |
| После перехода форма снова требует токен | Проверьте роль, вкладку и имя хоста. Сеанс действует до часа и завершается при перезапуске соответствующего процесса. Войдите с [токеном нужной роли](mock.md#управление-через-браузер). |
| «Ожидает подтверждения» после нажатия «Пополнить» | Откройте платёж у оператора по ссылке из карточки. Если платёж уже подтверждён, проверьте статус доставки. «Обновить» в магазине только перечитывает данные. |
| Неактивна кнопка «Оплатить одновременно» | Выберите два разных неоплаченных заказа. Остатка должно хватать на каждый из них по отдельности, но не на оба вместе. При необходимости [создайте заказ](buyer-ui.md#как-создать-заказ) и обновите список. |
| Пополнение висит в `pending` | Сопоставьте сумму, валюту и статус мока по `topup_id` через lookup. При `pending` или `authorized` дождитесь финала. При `succeeded` проверьте доставку по `event_id` и обработку по `payment_id`. HTTP 202 подтверждает запись в очередь. При пропуске запустите сверку. [Приём и зачисление](topups.md#как-отличить-приём-от-зачисления). |
| Оператор вернул финал, магазин требует разбора | Прочитайте `needs_review` и `review_reason` из `GET /api/topups/{id}`, сохраните ID запроса, платежа, пополнения и события. Проверьте согласованность ссылки, суммы, валюты и владельца. [Расхождения и доступ](reports/stage11/protocol.md#ac11-подлинность-расхождения-и-доступ). |
| Сверка длится дольше ожидаемого или вернула `partial` / `error` | Читайте существующий отчёт по `run_id`. Проверьте `reason`, `interrupted`, `problematic` и `unprocessed`, затем строки `reconcile attempt` по этому ID. При 429 учитывайте `Retry-After`. При потере ответа на запуск сначала проверьте историю. [Чтение отчёта](reconciliation.md#как-читать-отчёт). |
| Одна из двух одновременных покупок отклонена | Проверьте оба ответа, статусы обоих заказов, списание и остаток. При $100 и двух заказах по $80 ожидаются один успех, один `409 insufficient_funds`, одно списание $80 и остаток $20. [AC06 в протоколе](reports/stage11/protocol.md#ac06-одновременная-покупка). |

## Решения, проверки и пределы стенда

- Локальный мок даёт управляемую потерю доставки и отдельный запрос статуса. При интеграции с реальным оператором уточняются срок действия ключа, правила подтверждения доставки и поддержка поиска по ссылке магазина. [Мок и варианты доставки](mock.md#доставка-и-сбои) · [Разбор вариантов интеграции](research/stage-1-review.md#до-проектирования-api-и-данных).
- Подписанный вебхук записывается во входящую очередь. Вебхук и сверка используют одну транзакцию зачисления с единственным движением. Сверка ищет ожидающие платежи по `topup_id` независимо от возраста. Вручную можно запустить цикл при выключенной автоматике. Обычный профиль запускает сверку при старте и по таймеру. [Денежные гарантии](architecture.md#денежные-гарантии) · [Настройки сверки](reconciliation.md#настройки).
- Списание блокирует кошелёк и заказ. AC06 воспроизводится из корня командой `python3 -B scripts/test-payments.py`. В протоколе 100 из 100 пар перекрылись и дали ожидаемый результат. [Барьер и проверки](payments.md#проверки-этапа-8) · [Команда и результаты AC06](reports/stage11/protocol.md#ac06-одновременная-покупка).
- Оба профиля AC09 запускаются через `python3 -B scripts/test-load.py --profile both --output "$out/ac09.json"`, где `out` — новый каталог, например `out=$(mktemp -d)`. На этапе 11 в ручном профиле было 108 зачислений до сверки и 12 / 0 восстановлений. В автоматическом зафиксированы 21 пересечение и 32 восстановления. При [повторе после аудита](reports/pdf-audit.md) в автоматическом профиле получены 22 пересечения и 31 восстановление. В обоих профилях 120 уникальных зачислений и $120. Сверяйте задержки ответа и зачисления по отдельности. [Команды и параметры](load.md#как-повторить) · [Оба профиля в протоколе](reports/stage11/protocol.md#ac09-переменная-нагрузка) · [Исходные измерения](reports/stage11/ac09.json.gz).
- Демо использует USD в целых центах, фиксированного покупателя и локальную доверенную сеть. Регистрация, реальные карты, возвраты и конвертация вне демо. Нагрузочный прогон характеризует локальный стенд с одним экземпляром магазина, без оценки длительной нагрузки. [Допущения](assumptions.md) · [Границы процессов](runtime.md#границы-процессов) · [Ограничения измерений](load.md#интерпретация-и-ограничения).

[Протокол этапа 11](reports/stage11/protocol.md) содержит команды, настройки, ожидаемые и фактические результаты AC01–AC11 и AC14–AC18.
