SET LOCAL ROLE mock_app;
SET LOCAL search_path = mock;
DO $$
BEGIN
    PERFORM pg_temp.expect_error('42501', 'SELECT * FROM shop.orders');
    PERFORM pg_temp.expect_error('42501', 'INSERT INTO shop.orders DEFAULT VALUES');
    PERFORM pg_temp.expect_error('42501', 'UPDATE mock_payments SET amount = 1');
    PERFORM pg_temp.expect_error('42501', 'UPDATE mock_events SET body = body');
    PERFORM pg_temp.expect_error('42501', 'UPDATE mock_events SET status = status');
    PERFORM pg_temp.expect_error('42501', 'UPDATE mock_events SET max_tries = 1');
    PERFORM pg_temp.expect_error('42501', 'DELETE FROM mock_events');
    PERFORM pg_temp.expect_error('42501', 'TRUNCATE mock_events');

    INSERT INTO mock_payments VALUES (gen_random_uuid()::text, gen_random_uuid(), gen_random_uuid(),
                                      1, 'USD', 'pending', now(), now());
    PERFORM pg_temp.expect_error('23505', $q$INSERT INTO mock_payments
        SELECT gen_random_uuid()::text, topup_id, owner_id, amount, currency, status, now(), now()
        FROM mock_payments$q$);
    PERFORM pg_temp.expect_error('23514', $q$INSERT INTO mock_payments
        VALUES (gen_random_uuid()::text, gen_random_uuid(), gen_random_uuid(),
                0, 'USD', 'pending', now(), now())$q$);
    PERFORM pg_temp.expect_error('23514', $q$INSERT INTO mock_events
        SELECT gen_random_uuid()::text, payment_id, false, status, now(), ''::bytea,
               'send', 'waiting', 0, 3, now(), NULL FROM mock_payments$q$);
    PERFORM pg_temp.expect_error('23514', $q$INSERT INTO mock_events
        SELECT gen_random_uuid()::text, payment_id, false, status, now(), 'test'::bytea,
               'send', 'waiting', 0, 2, now(), NULL FROM mock_payments$q$);
    INSERT INTO mock_events
    SELECT gen_random_uuid()::text, payment_id, false, status, now(), decode('00ff20', 'hex'),
           'send', 'waiting', 0, 1, now(), NULL FROM mock_payments;
    PERFORM pg_temp.expect_error('23505', $q$INSERT INTO mock_events
        SELECT gen_random_uuid()::text, payment_id, false, status, now(), body,
               'hold', 'dropped', 0, 0, NULL, 'hold' FROM mock_events$q$);
    PERFORM pg_temp.expect_error('23514', $q$INSERT INTO mock_events
        SELECT gen_random_uuid()::text, payment_id, true, status, now(), body,
               'send', 'waiting', 0, 3, now(), NULL FROM mock_events$q$);
    PERFORM pg_temp.expect_error('23514', 'UPDATE mock_events SET tries = 2');
    PERFORM pg_temp.expect_error('23514', 'UPDATE mock_events SET next_try_at = NULL');
    PERFORM pg_temp.expect_error('23514', $q$UPDATE mock_events SET delivery_state = 'delivered',
        next_try_at = NULL$q$);
    UPDATE mock_events SET tries = 1;
    PERFORM pg_temp.expect_error('23514', $q$UPDATE mock_events SET delivery_state = 'dropped',
        next_try_at = NULL$q$);
    UPDATE mock_events SET delivery_state = 'delivered', next_try_at = NULL;
    UPDATE mock_payments SET status = 'succeeded', updated_at = now();
    IF NOT EXISTS (SELECT FROM mock_events WHERE body = decode('00ff20', 'hex') AND status = 'pending') THEN
        RAISE EXCEPTION 'Снимок события изменился';
    END IF;
    INSERT INTO mock_events
    SELECT gen_random_uuid()::text, payment_id, true, status, occurred_at, 'copy'::bytea,
           'hold', 'dropped', 0, 0, NULL, 'hold' FROM mock_events;
    INSERT INTO mock_events
    SELECT gen_random_uuid()::text, payment_id, false, status, now(), 'final'::bytea,
           'drop', 'dropped', 0, 0, NULL, 'drop' FROM mock_payments;
    PERFORM pg_temp.expect_error('23514', $q$UPDATE mock_events SET stop_reason = NULL WHERE mode = 'drop'$q$);
END $$;
RESET ROLE;
