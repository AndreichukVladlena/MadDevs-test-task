SET LOCAL ROLE mock_owner;

CREATE TABLE mock.mock_payments (
    payment_id text PRIMARY KEY,
    topup_id uuid NOT NULL UNIQUE,
    owner_id uuid NOT NULL,
    amount bigint NOT NULL CHECK (amount BETWEEN 1 AND 100000000),
    currency text NOT NULL CHECK (currency = 'USD'),
    status text NOT NULL CHECK (status IN ('pending', 'authorized', 'succeeded', 'failed')),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL
);

CREATE TABLE mock.mock_events (
    event_id text PRIMARY KEY,
    payment_id text NOT NULL REFERENCES mock.mock_payments,
    is_copy boolean NOT NULL,
    status text NOT NULL CHECK (status IN ('pending', 'authorized', 'succeeded', 'failed')),
    occurred_at timestamptz NOT NULL,
    body bytea NOT NULL CHECK (octet_length(body) > 0),
    mode text NOT NULL CHECK (mode IN ('send', 'hold', 'drop')),
    delivery_state text NOT NULL CHECK (delivery_state IN ('waiting', 'delivered', 'dropped')),
    tries integer NOT NULL DEFAULT 0,
    max_tries integer NOT NULL,
    next_try_at timestamptz,
    stop_reason text CHECK (btrim(stop_reason) <> ''),
    CHECK (NOT is_copy OR mode = 'hold'),
    CHECK (tries BETWEEN 0 AND max_tries),
    CHECK (
        (mode = 'send' AND max_tries IN (1, 3) AND (
            (delivery_state = 'waiting' AND next_try_at IS NOT NULL AND stop_reason IS NULL)
            OR (delivery_state = 'delivered' AND tries > 0 AND next_try_at IS NULL AND stop_reason IS NULL)
            OR (delivery_state = 'dropped' AND next_try_at IS NULL AND stop_reason IS NOT NULL)
        ))
        OR (mode IN ('hold', 'drop') AND max_tries = 0 AND delivery_state = 'dropped'
            AND next_try_at IS NULL AND stop_reason IS NOT NULL AND stop_reason = mode)
    )
);
CREATE UNIQUE INDEX mock_events_original ON mock.mock_events (payment_id, status) WHERE is_copy = false;
CREATE INDEX mock_events_ready ON mock.mock_events (next_try_at, event_id)
    WHERE mode = 'send' AND delivery_state = 'waiting' AND tries < max_tries;

GRANT SELECT, INSERT ON mock.mock_payments, mock.mock_events TO mock_app;
GRANT UPDATE (status, updated_at) ON mock.mock_payments TO mock_app;
GRANT UPDATE (delivery_state, tries, next_try_at, stop_reason) ON mock.mock_events TO mock_app;

RESET ROLE;
