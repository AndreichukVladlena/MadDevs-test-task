SET LOCAL ROLE shop_app;
SET LOCAL search_path = shop;
DO $$
DECLARE
    t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['ledger', 'attempts'] LOOP
        IF has_any_column_privilege(t, 'UPDATE') OR has_table_privilege(t, 'DELETE, TRUNCATE') THEN
            RAISE EXCEPTION 'Можно менять историю %', t;
        END IF;
        PERFORM pg_temp.expect_error('42501', format('UPDATE %I SET id = id', t));
        PERFORM pg_temp.expect_error('42501', format('DELETE FROM %I', t));
        PERFORM pg_temp.expect_error('42501', format('TRUNCATE %I', t));
    END LOOP;
    PERFORM pg_temp.expect_error('42501', 'UPDATE orders SET price = 1');
    PERFORM pg_temp.expect_error('42501', 'UPDATE orders SET name = name');
    PERFORM pg_temp.expect_error('42501', 'UPDATE orders SET create_key = NULL');
    PERFORM pg_temp.expect_error('42501', 'UPDATE orders SET owner_id = owner_id');
    PERFORM pg_temp.expect_error('42501', 'DELETE FROM orders');
    PERFORM pg_temp.expect_error('42501', $q$INSERT INTO orders(owner_id,price,status)
        SELECT owner_id, 1, 'paid' FROM wallets$q$);
    PERFORM pg_temp.expect_error('42501', 'UPDATE topups SET amount = 1');
    PERFORM pg_temp.expect_error('42501', 'UPDATE inbox SET facts = facts');
    PERFORM pg_temp.expect_error('42501', 'UPDATE inbox SET body_sha256 = body_sha256');
    PERFORM pg_temp.expect_error('42501', 'UPDATE run_items SET position = 1');
    PERFORM pg_temp.expect_error('23514', 'UPDATE wallets SET balance = -1');

    PERFORM 1 FROM wallets FOR UPDATE;
    INSERT INTO topups (id, owner_id, key, amount, currency, provider, payment_id, created_at, status)
    SELECT gen_random_uuid(), owner_id, gen_random_uuid()::text, 5000, 'USD', 'mock',
           gen_random_uuid()::text, now(), 'pending'
    FROM wallets CROSS JOIN generate_series(1,2)
    WHERE owner_id = '11111111-1111-4111-8111-111111111111';

    PERFORM pg_temp.expect_error('23505', $q$INSERT INTO topups
        SELECT gen_random_uuid(), owner_id, key, amount, currency, provider, NULL, now(), 'pending'
        FROM topups LIMIT 1$q$);
    PERFORM pg_temp.expect_error('23505', $q$INSERT INTO topups
        SELECT gen_random_uuid(), owner_id, gen_random_uuid()::text, amount, currency,
               provider, payment_id, now(), 'pending' FROM topups LIMIT 1$q$);
    PERFORM pg_temp.expect_error('23514', $q$INSERT INTO topups
        SELECT gen_random_uuid(), owner_id, gen_random_uuid()::text, 100000001, 'USD',
               provider, NULL, now(), 'pending' FROM topups LIMIT 1$q$);
    PERFORM pg_temp.expect_error('23514', $q$UPDATE topups SET status = 'credited', payment_id = NULL$q$);

    INSERT INTO inbox (id, provider, event_id, received_at, signed_at, facts, body_sha256, next_try_at)
    SELECT gen_random_uuid(), provider, gen_random_uuid()::text, now(), now(),
           jsonb_build_object('topup_id', id, 'payment_id', payment_id, 'owner_id', owner_id,
                              'amount_cents', amount::text, 'currency', currency, 'status', 'succeeded'),
           sha256('test'::bytea), now()
    FROM topups ORDER BY id LIMIT 1;
    PERFORM pg_temp.expect_error('23505', $q$INSERT INTO inbox
        SELECT gen_random_uuid(), provider, event_id, now(), now(), facts, sha256('other'), now()
        FROM inbox$q$);
    PERFORM pg_temp.expect_error('23514', $q$INSERT INTO inbox
        SELECT gen_random_uuid(), provider, gen_random_uuid()::text, now(), now(), facts,
               substring(body_sha256 FOR 31), now() FROM inbox$q$);
    PERFORM pg_temp.expect_error('23514', 'UPDATE inbox SET processed_at = now()');
    PERFORM pg_temp.expect_error('23514', $q$UPDATE inbox SET result = 'duplicate'$q$);
    PERFORM pg_temp.expect_error('23514', 'UPDATE inbox SET tries = -1');
    PERFORM 1 FROM inbox FOR UPDATE SKIP LOCKED;
    INSERT INTO issues (id, provider, claimed_ref, event_id, reason, created_at, next_try_at)
    SELECT gen_random_uuid(), provider, gen_random_uuid(), event_id, 'event_conflict', now(), now()
    FROM inbox;
    UPDATE issues SET tries=1, retry_after_at=now();
    PERFORM pg_temp.expect_error('23514', 'UPDATE issues SET tries = -1');

    INSERT INTO runs (id, trigger_kind, started_at, status) VALUES (gen_random_uuid(), 'manual', now(), 'running');
    PERFORM pg_temp.expect_error('23505', $q$INSERT INTO runs (id, trigger_kind, started_at, status)
        VALUES (gen_random_uuid(), 'timer', now(), 'running')$q$);
    PERFORM pg_temp.expect_error('23514', 'UPDATE runs SET interrupted = true');
    PERFORM pg_temp.expect_error('23514', $q$UPDATE runs SET status = 'success'$q$);
    PERFORM pg_temp.expect_error('23514', $q$UPDATE runs SET status = 'partial', finished_at = now()$q$);
    INSERT INTO run_items (run_id, topup_id, position, result)
    SELECT r.id, p.id, 1, 'todo' FROM runs r CROSS JOIN topups p ORDER BY p.id DESC LIMIT 1;
    PERFORM pg_temp.expect_error('23505', $q$INSERT INTO run_items
        SELECT r.id, p.id, 1, 'todo' FROM runs r CROSS JOIN topups p ORDER BY p.id LIMIT 1$q$);
    PERFORM pg_temp.expect_error('23514', $q$UPDATE run_items SET result = 'checked'$q$);
    PERFORM pg_temp.expect_error('23514', $q$UPDATE run_items SET result = 'problem'$q$);
    UPDATE run_items SET result = 'checked', checked_at = now();
    PERFORM pg_temp.expect_error('23514', $q$UPDATE runs SET status = 'success',
        finished_at = now(), interrupted = true$q$);
    UPDATE runs SET status = 'success', finished_at = now(), interrupted = true, reason = 'interrupted';

    -- До положительных вставок, чтобы уникальный индекс не маскировал ошибку FK.
    PERFORM pg_temp.expect_error('23503', $q$INSERT INTO ledger
        SELECT gen_random_uuid(), '33333333-3333-4333-8333-333333333333', amount, now(),
               'webhook', p.id, p.provider, payment_id, NULL, NULL, i.id, NULL
        FROM topups p CROSS JOIN inbox i LIMIT 1$q$);
    PERFORM pg_temp.expect_error('23503', $q$INSERT INTO ledger
        SELECT gen_random_uuid(), owner_id, amount, now(), 'reconciliation',
               p.id, provider, payment_id, NULL, NULL, NULL, r.id
        FROM topups p CROSS JOIN runs r ORDER BY p.id LIMIT 1$q$);
    PERFORM pg_temp.expect_error('23514', $q$INSERT INTO ledger
        SELECT gen_random_uuid(), owner_id, amount, now(), 'webhook', id, provider, payment_id
        FROM topups$q$);
    PERFORM pg_temp.expect_error('23514', $q$INSERT INTO ledger
        SELECT gen_random_uuid(), owner_id, amount, now(), 'webhook', p.id, NULL, payment_id,
               NULL, NULL, i.id, NULL FROM topups p CROSS JOIN inbox i$q$);
    PERFORM pg_temp.expect_error('23514', $q$INSERT INTO ledger
        SELECT gen_random_uuid(), owner_id, amount, now(), 'reconciliation', p.id, p.provider,
               payment_id, NULL, NULL, i.id, run_id
        FROM topups p JOIN run_items ri ON ri.topup_id = p.id CROSS JOIN inbox i$q$);
    PERFORM pg_temp.expect_error('23514', $q$INSERT INTO ledger
        SELECT gen_random_uuid(), owner_id, -1, now(), 'webhook', p.id, p.provider,
               payment_id, NULL, NULL, i.id, NULL FROM topups p CROSS JOIN inbox i$q$);

    INSERT INTO ledger (id, owner_id, delta, posted_at, source, topup_id, provider, payment_id, inbox_id)
    SELECT gen_random_uuid(), owner_id, amount, now(), 'webhook', p.id, p.provider, payment_id, i.id
    FROM topups p CROSS JOIN inbox i ORDER BY p.id LIMIT 1;
    PERFORM pg_temp.expect_error('23505', $q$INSERT INTO ledger
        SELECT gen_random_uuid(), owner_id, amount, now(), 'webhook', p.id, p.provider,
               payment_id, NULL, NULL, i.id, NULL FROM topups p CROSS JOIN inbox i ORDER BY p.id DESC LIMIT 1$q$);
    INSERT INTO ledger (id, owner_id, delta, posted_at, source, topup_id, provider, payment_id, run_id)
    SELECT gen_random_uuid(), owner_id, amount, now(), 'reconciliation', p.id, provider, payment_id, run_id
    FROM topups p JOIN run_items ri ON ri.topup_id = p.id;
    UPDATE inbox SET processed_at = now(), result = 'credited';
    UPDATE topups SET status = 'credited';
    -- Другое событие с неизвестной связью и валютой сохраняется для разбора.
    INSERT INTO inbox (id, provider, event_id, received_at, signed_at, facts, body_sha256, next_try_at)
    SELECT gen_random_uuid(), provider, gen_random_uuid()::text, now(), now(),
           facts || jsonb_build_object('currency', 'EUR', 'topup_id', gen_random_uuid()),
           sha256('conflict'), now() FROM inbox;
    PERFORM pg_temp.expect_error('23505', $q$INSERT INTO ledger
        SELECT gen_random_uuid(), owner_id, amount, now(), 'webhook', p.id, p.provider,
               payment_id, NULL, NULL, i.id, NULL FROM topups p CROSS JOIN inbox i
        WHERE i.processed_at IS NULL ORDER BY p.id DESC LIMIT 1$q$);

    PERFORM pg_temp.expect_error('23503', $q$INSERT INTO attempts
        SELECT gen_random_uuid(), '33333333-3333-4333-8333-333333333333', id,
               gen_random_uuid()::text, now(), 'paid' FROM orders LIMIT 1$q$);
    INSERT INTO attempts
    SELECT gen_random_uuid(), owner_id, id, gen_random_uuid()::text, now(), 'paid'
    FROM orders ORDER BY id LIMIT 1;
    PERFORM pg_temp.expect_error('23505', $q$INSERT INTO attempts
        SELECT gen_random_uuid(), owner_id, order_id, gen_random_uuid()::text, now(), 'paid' FROM attempts$q$);
    PERFORM pg_temp.expect_error('23505', $q$INSERT INTO attempts
        SELECT gen_random_uuid(), owner_id, order_id, key, now(), 'already_paid' FROM attempts$q$);
    PERFORM pg_temp.expect_error('23503', $q$INSERT INTO ledger
        SELECT gen_random_uuid(), o.owner_id, -price, now(), 'order', NULL, NULL, NULL, o.id, a.id
        FROM orders o JOIN attempts a ON a.order_id <> o.id$q$);
    PERFORM pg_temp.expect_error('23514', $q$INSERT INTO ledger
        SELECT gen_random_uuid(), owner_id, 8000, now(), 'order', NULL, NULL, NULL, order_id, id
        FROM attempts$q$);
    INSERT INTO ledger (id, owner_id, delta, posted_at, source, order_id, attempt_id)
    SELECT gen_random_uuid(), a.owner_id, -price, now(), 'order', order_id, a.id
    FROM attempts a JOIN orders o ON o.id = a.order_id;
    PERFORM pg_temp.expect_error('23505', $q$INSERT INTO ledger
        SELECT gen_random_uuid(), owner_id, -8000, now(), 'order', NULL, NULL, NULL, order_id, id
        FROM attempts$q$);
    UPDATE orders SET status = 'paid' WHERE id IN (SELECT order_id FROM attempts);
    INSERT INTO orders(owner_id, name, price, create_key)
    SELECT owner_id, 'Тест', 1, 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa' FROM wallets;
    PERFORM pg_temp.expect_error('23505', $q$INSERT INTO orders(owner_id, name, price, create_key)
        SELECT owner_id, name, price, create_key FROM orders WHERE create_key IS NOT NULL LIMIT 1$q$);
    PERFORM pg_temp.expect_error('23514', $q$INSERT INTO orders(owner_id, name, price, create_key)
        SELECT owner_id, ' ', 1, gen_random_uuid() FROM wallets$q$);
    UPDATE wallets SET balance = 2000 WHERE owner_id = '11111111-1111-4111-8111-111111111111';
END $$;
RESET ROLE;
