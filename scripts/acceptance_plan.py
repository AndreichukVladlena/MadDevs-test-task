"""Команды приёмки и подтверждения, необходимые для каждого критерия."""
from dataclasses import dataclass
from typing import Dict, Tuple


@dataclass(frozen=True)
class Case:
    title: str
    settings: str
    expected: str


CASES = {
    "AC01": Case("Штатный путь без сверки", "Автоматика выключена, прогретый стенд, два заказа по $80.",
                 "В Chrome видны ожидание и результат. Вебхук даёт +$100, оплачивается один заказ, "
                 "в истории +$100 и −$80, остаток $20. Сверок 0, средства доступны за ≤ 2 с."),
    "AC02": Case("Ввод суммы и отказ оператора", "Чистые данные для проверки отказа, денежная граница Int64.",
                 "Неверные суммы отклонены до вызова мока. $0.01 и $1 000 000 допустимы. "
                 "Отказ на $12.34 виден, остаток $0. Повтор и поздний статус безопасны. "
                 "При M−2 и ожидаемых 2 центах лишний цент даёт 422, повтор не занимает запас, подтверждение даёт M."),
    "AC03": Case("Потеря уведомления и повторная сверка", "Автоматика выключена, два пополнения по $50.",
                 "Оператор возвращает оба платежа. Остаток $50 → $100, два зачисления. "
                 "Восстановлен только пропущенный платёж, повтор не меняет историю."),
    "AC04": Case("Позднее уведомление", "Автоматическая сверка, вебхук $100 задержан.",
                 "Цикл восстанавливает $100. Поздняя доставка и оба вида дублей оставляют исходное "
                 "движение и ссылку на запуск. UPDATE и DELETE для роли приложения запрещены."),
    "AC05": Case("Перезапуск во время доставки", "Магазин остановлен при доставке $100, повтор мока выключен.",
                 "Стартовая сверка восстанавливает платёж. После второго рестарта $100 и одно зачисление."),
    "AC06": Case("Одновременная покупка", "100 независимых прогонов, $100, два заказа по $80, два клиента.",
                 "Обе транзакции перекрываются. В каждом прогоне 200 и 409 insufficient_funds, "
                 "оплачен один заказ, одно списание, $20. Требуются 100 из 100 и пример запросов."),
    "AC07": Case("Гонка вебхука и сверки", "Один подтверждённый платёж $100, ручная сверка и вебхук.",
                 "Одно зачисление. Источник и ссылка на запуск соответствуют победителю. Повторы безопасны."),
    "AC08": Case("Повтор оплаты и сбой при списании", "$160 для гонки за один заказ, $100 для отката и потери ответа.",
                 "При конкуренции за заказ списание одно, второй заказ доводит остаток до $0. "
                 "После отката остаток $100. Повтор после COMMIT сохраняет $20, конфликт ключа не списывает."),
    "AC09": Case("Переменная нагрузка", "Два чистых стенда. 10 / 100 / 10 платежей по $1, 1 / 20 / 1 клиент. "
                 "Каждый десятый вебхук пропущен, остальные доставлены дважды. Автотик 5 с, ожидание фазы до 60 с.",
                 "Без автоматики 108 зачислений до сверки и 12 / 0 восстановлений по двум запускам. "
                 "С автоматикой наблюдается перекрытие. В обоих профилях 120 уникальных зачислений, "
                 "$120, пустые очереди и замеры по фазам."),
    "AC10": Case("Временная недоступность оператора", "51 платёж, партия 25, параллелизм 2, автоматическая сверка.",
                 "Цикл завершается ошибкой с причиной без зачисления. Проверены паузы, бюджеты и параллелизм, "
                 "платёж отмечен долго ожидающим. Следующий разрешённый цикл зачисляет $25 один раз."),
    "AC11": Case("Подлинность, расхождения и доступ", "Вебхуки с граничными временами ±300 и ±301 с, два владельца.",
                 "Неверная подпись и просрочка отклонены. Свежая доставка зачисляет. "
                 "Расхождения и конфликт финальных статусов диагностированы без лишних движений. "
                 "Изменённые байты дают 409, чужие данные недоступны, подмена цены даёт 400."),
    "AC14": Case("Повтор создания платежа после потери ответа", "Независимые прогоны, $100, автоматика выключена.",
                 "Параллельные повторы дают одну попытку и один платёж, изменённые параметры конфликтуют. "
                 "Новый ключ проходит. Ранний вебхук даёт одно зачисление. "
                 "После потери и ответа, и вебхука платёж без внешнего ID восстанавливается после рестарта."),
    "AC15": Case("Повтор отказа после пополнения", "$0 при первом запросе, затем +$100 и рестарт магазина.",
                 "В Chrome повтор использует исходный ключ. После рестарта исходный ключ возвращает "
                 "сохранённый отказ, новый ключ списывает $80 ровно один раз."),
    "AC16": Case("Сбой на границе подтверждения доставки", "Автоматика выключена, чистые данные и $100 на каждый сбой.",
                 "Ошибочный приём не подтверждён. Сохранённое событие переживает рестарт, откат не меняет баланс, "
                 "потеря ответа COMMIT разрешается чтением. Мок сохраняет бюджет и срок, пересылает те же "
                 "байты со свежей подписью. hold, drop и исчерпание не запускают новые доставки."),
    "AC17": Case("Старый платёж с поздним подтверждением", "Старый платёж $100 без вебхука, автоматические циклы.",
                 "Два цикла authorized сохраняют pending и $0, следующий после подтверждения возвращает "
                 "$100, далее новых движений нет."),
    "AC18": Case("Частичная сверка и совпадение запусков", "Пять платежей по $10, партии по 2, одно чтение за раз.",
                 "Три варианта сбоя дают счётчики 5/2/2/1/2, 5/2/0/3/2, 5/5/0/0/5. "
                 "Возобновление приоритетно обходит todo по position и сохраняет старые движения. "
                 "Ручной запуск присоединяется к автоматическому, итог $50."),
}


@dataclass(frozen=True)
class Step:
    id: str
    command: Tuple[str, ...]
    settings: str
    parser: str
    checks: Dict[str, Tuple[str, ...]]
    timeout: int = 900


def python_step(id, script, settings, parser, checks, timeout=900, extra=()):
    return Step(id, ("python3", "-B", "scripts/" + script, *extra), settings, parser, checks, timeout)


def go_step(id, settings, checks):
    return Step(id, ("sh", f"scripts/test-{id}.sh"), settings, "go", checks)


UI_ADAPTIVE = "OK вход, запрет доступа, границы суммы, адаптивность"
UI_PURCHASE = "OK AC01 пополнение, защита от повтора, фокус, оплата и ссылки истории"
UI_REFUSAL = "OK AC02 отказ оператора, AC15 потерянный 409 и исходный ключ после входа"
UI_RECOVERED = "OK потеря ответа пополнения, сверка, поздняя доставка, устаревшие данные и выход"
UI_FINAL = "OK поздний вебхук обработан как дубль, в API и БД 5 движений и 9000 центов"

PAY_RACE = "OK AC06 100/100, 0 нарушений, две транзакции в каждом прогоне, остаток 2000 центов"
PAY_SAME = "OK AC08 один заказ, разные и совпадающие ключи, точный остаток"
PAY_ROLLBACK = "OK AC08 полный откат, потеря ответа после COMMIT, повтор и конфликт ключа"
PAY_ACCESS = "OK AC11 второй владелец, приоритет доступа и серверная цена"
PAY_REFUSAL = "OK AC15 отказ сохранён после пополнения, рестарта и последующей оплаты"
LATENCY_FINAL = "OK без сверки, +100 USD, оплачен один заказ за 80 USD, остаток 20 USD"


PLAN = (
    Step("check", ("make", "check"), "Go vet, модульные тесты без БД, gofmt в закреплённом образе.",
         "exit", {}),
    go_step("operator", "Роль mock_app, отдельная БД, оператор и очередь доставки.", {
        "AC03": ("TestLookup",),
        "AC14": ("TestPayment",),
        "AC16": ("TestDeliver", "TestFailedDeliveries", "TestExplicitRetry", "TestRestart", "TestInterruptedRequest"),
    }),
    go_step("shop-api", "HTTP-мультиплексор, клиент мока, роль shop_app и второй владелец.", {
        "AC02": ("TestAmount", "TestCreateValidation", "TestCreatePassesCurrencyAndMapsCommandErrors",
                 "TestCreatePassesCurrencyAndMapsCommandErrors/balance_limit_exceeded"),
        "AC10": ("TestTimeoutIncludesResponseBody", "TestHTTPErrorAndBackoff"),
        "AC11": ("TestShopPostgresRead", "TestBuyerAccessAndRouting", "TestInvalidWebhook",
                 "TestWebhookFreshnessAndOriginalBytes", "TestWebhookFreshnessAndOriginalBytes/-301",
                 "TestWebhookFreshnessAndOriginalBytes/-300", "TestWebhookFreshnessAndOriginalBytes/0",
                 "TestWebhookFreshnessAndOriginalBytes/300",
                 "TestWebhookFreshnessAndOriginalBytes/301"),
    }),
    go_step("shop-transactions", "Транзакции магазина с PostgreSQL, роль shop_app.", {
        "AC02": ("TestPendingLimit", "TestFinalAndLateEvents"),
        "AC11": ("TestUnknownLink", "TestConflictingPaymentAcrossOwners", "TestIssuesCheckedIndividually"),
        "AC14": ("TestLostResponseParallelRetry", "TestEarlyWebhook"),
        "AC16": ("TestAcceptFailureAndRestart", "TestRollbackAndRetries", "TestLostCommitAcknowledgements"),
    }),
    python_step("topups", "test-topups.py", "HTTP и PostgreSQL, автоматика выключена. "
                "Скрипт запускает smoke и db/test.sh с проверкой прав shop_app.", "sidecar", {
                    "AC02": ("AC02",), "AC11": ("AC11",),
                    "AC14": ("AC14",), "AC16": ("AC16",),
                }),
    go_step("reconcile-storage", "PostgreSQL, чистые данные на каждый тест хранилища.", {
        "AC04": ("TestReconcileStorageWebhook",),
        "AC07": ("TestReconcileStorageWebhook",),
        "AC14": ("TestReconcileStorageAbsent", "TestReconcileStorageStaleAbsent"),
        "AC18": ("TestReconcileStorageAC18Exhausted", "TestReconcileStorageAC18FirstBatch",
                 "TestReconcileStorageAC18LastCommit", "TestReconcileStorageOrder",
                 "TestReconcileStorageQueueProgress", "TestReconcileStorageJoin"),
    }),
    go_step("reconcile-ops", "HTTP-маршруты диагностики и история запусков PostgreSQL.", {
        "AC03": ("TestOpsPostgresAC18",),
        "AC18": ("TestOpsPostgresAC18",),
    }),
    python_step("reconciliation", "test-reconciliation.py", "Ручные и автоматические циклы, "
                "изолированные данные, контролируемые сбои, ожидание результата с дедлайном.", "sidecar", {
                    id: (id,) for id in ("AC03", "AC04", "AC05", "AC07", "AC10", "AC14", "AC17", "AC18")
                }),
    go_step("payment-api", "HTTP, PostgreSQL, проверка владения, ответов и сохранённых попыток.", {
        "AC11": ("TestOrderPaymentPostgresHTTP",),
        "AC15": ("TestOrderPaymentPostgresHTTP",),
    }),
    go_step("payment-storage", "PostgreSQL, барьеры и триггер сбоя записи статуса.", {
        "AC06": ("TestPaymentStorageDifferentOrders",),
        "AC08": ("TestPaymentStorageSameOrder", "TestPaymentStorageSameKey", "TestPaymentStorageRollback",
                 "TestPaymentStorageLostResponses", "TestPaymentAfterRestart"),
        "AC15": ("TestPaymentStorageLostResponses", "TestPaymentAfterRestart"),
    }),
    python_step("payments", "test-payments.py", "HTTP и PostgreSQL, автоматика выключена, блокировка кошелька "
                "до входа обеих транзакций, два независимых соединения.", "payments", {
                    "AC06": (PAY_RACE, "100 пар запросов"), "AC08": (PAY_SAME, PAY_ROLLBACK),
                    "AC11": (PAY_ACCESS,), "AC15": (PAY_REFUSAL,),
                }, timeout=1800),
    Step("buyer-client", ("node", "--test", "--test-reporter=tap", "scripts/test-buyer-client.mjs"),
         "Тесты клиента без браузера и сети.", "node", {
             "AC02": ("AC02 проверяет формат и точные границы суммы до отправки",),
             "AC14": ("потерянный ответ сохраняет пополнение для явного повтора только владельцем",
                      "после успешной команды и временного сбоя чтения обновляет снимок без второго POST"),
             "AC15": ("AC15 сохраняет ключ оплаты при 503, учитывает Retry-After и завершает повтор при 409",),
         }, 60),
    python_step("buyer-ui", "test-buyer-ui.py", "Google Chrome headless, Playwright, автоматика выключена, "
                "Playwright до 150 с, повторное чтение PostgreSQL.", "browser", {
                    "AC01": (UI_PURCHASE, UI_FINAL),
                    "AC02": (UI_ADAPTIVE, UI_REFUSAL),
                    "AC03": (UI_RECOVERED, UI_FINAL),
                    "AC11": (UI_ADAPTIVE,),
                    "AC14": (UI_RECOVERED, UI_FINAL),
                    "AC15": (UI_REFUSAL,),
                }),
    python_step("load-analysis", "load_analysis_test.py", "Фикстуры измерений и проверки источников без Docker.",
                "unittest", {"AC09": ("модульные тесты расчётов",)}, timeout=60),
    python_step("latency", "test-latency.py", "Прогрев make smoke, автоматика выключена. Замеры "
                "от получения вебхука по часам процесса shop.", "latency", {
                    "AC01": (LATENCY_FINAL, "замеры AC01"),
                }),
    python_step("load", "test-load.py", "Оба профиля последовательно, отдельный JSON, без параллельных групп.",
                "load", {"AC09": ("оба профиля AC09",)}, timeout=2700,
                extra=("--profile", "both", "--output", "{artifact}")),
)
