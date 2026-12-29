BEGIN;
SET LOCAL search_path = pg_catalog;
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
    IF (SELECT count(*) FROM public.schema_migrations) <> 6
       OR (SELECT count(*) FROM shop.wallets) <> 1
       OR NOT EXISTS (SELECT FROM shop.wallets
                      WHERE owner_id = '11111111-1111-4111-8111-111111111111' AND balance = 0)
       OR (SELECT count(*) FROM shop.orders) <> 2
       OR EXISTS (SELECT FROM shop.orders WHERE price <> 8000 OR status <> 'unpaid')
       OR EXISTS (SELECT FROM shop.ledger) OR EXISTS (SELECT FROM shop.attempts)
       OR EXISTS (SELECT FROM shop.topups) OR EXISTS (SELECT FROM shop.inbox)
       OR EXISTS (SELECT FROM shop.issues) OR EXISTS (SELECT FROM shop.runs)
       OR EXISTS (SELECT FROM mock.mock_payments)
    THEN
        RAISE EXCEPTION 'Нужна отдельная чистая БД после миграций с данными A02';
    END IF;
    IF (SELECT count(*) FROM pg_roles WHERE rolname IN ('shop_owner', 'mock_owner') AND NOT rolcanlogin) <> 2
       OR EXISTS (SELECT FROM pg_tables WHERE schemaname IN ('shop', 'mock')
                  AND tableowner <> schemaname || '_owner')
       OR EXISTS (SELECT FROM pg_namespace WHERE nspname IN ('shop','mock')
                  AND pg_get_userbyid(nspowner) <> nspname || '_owner')
    THEN
        RAISE EXCEPTION 'Неверные владельцы схем или таблиц';
    END IF;
END $$;

-- Одна повторная вставка может нарушать сразу несколько ключей.
-- Проверяем каждый UNIQUE отдельно, независимо от имени ограничения.
DO $$
DECLARE
    required text[];
BEGIN
    FOR required IN VALUES (ARRAY['topup_id']), (ARRAY['provider', 'payment_id']),
                           (ARRAY['order_id']), (ARRAY['attempt_id']), (ARRAY['inbox_id'])
    LOOP
        IF NOT EXISTS (
            SELECT FROM pg_constraint c
            WHERE c.conrelid = 'shop.ledger'::regclass AND c.contype = 'u'
              AND ARRAY(
                  SELECT a.attname::text
                  FROM unnest(c.conkey) WITH ORDINALITY AS k(attnum, pos)
                  JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
                  ORDER BY k.pos
              ) = required
        ) THEN
            RAISE EXCEPTION 'Отсутствует UNIQUE на shop.ledger (%)', array_to_string(required, ', ');
        END IF;
    END LOOP;
END $$;

-- Только в этой транзакции. SECURITY INVOKER сохраняет полномочия проверяемой роли.
CREATE FUNCTION pg_temp.expect_error(expected text, command text) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    BEGIN
        EXECUTE command;
    EXCEPTION WHEN OTHERS THEN
        IF SQLSTATE = expected THEN RETURN; END IF;
        RAISE;
    END;
    RAISE EXCEPTION 'Ожидалась ошибка % для %', expected, command;
END $$;

-- Второй кошелёк только для отрицательных проверок связей владельца.
INSERT INTO shop.wallets VALUES ('33333333-3333-4333-8333-333333333333', 0);
\ir shop.sql
\ir mock.sql

-- Повтор с изменёнными данными внутри той же транзакции.
\ir ../migrate.sql
DO $$
BEGIN
    IF (SELECT count(*) FROM shop.wallets) <> 2
       OR (SELECT count(*) FROM shop.orders WHERE status = 'paid') <> 1
       OR (SELECT count(*) FROM shop.ledger) <> 3
       OR (SELECT count(*) FROM mock.mock_events) <> 3
       OR NOT EXISTS (SELECT FROM shop.wallets WHERE balance = 2000)
       OR EXISTS (SELECT FROM shop.wallets w
                  WHERE balance <> coalesce((SELECT sum(delta) FROM shop.ledger l
                                            WHERE l.owner_id = w.owner_id), 0))
    THEN
        RAISE EXCEPTION 'Данные не сохранились при повторе или не сходится баланс';
    END IF;
END $$;
ROLLBACK;

DO $$
BEGIN
    IF (SELECT count(*) FROM shop.wallets) <> 1 OR EXISTS (SELECT FROM shop.ledger)
       OR EXISTS (SELECT FROM mock.mock_events) THEN
        RAISE EXCEPTION 'Не удалось подтвердить откат';
    END IF;
END $$;
