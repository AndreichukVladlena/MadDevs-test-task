SET LOCAL ROLE shop_owner;

CREATE TABLE shop.wallets (
    owner_id uuid PRIMARY KEY,
    balance bigint NOT NULL DEFAULT 0 CHECK (balance >= 0)
);

CREATE TABLE shop.topups (
    id uuid PRIMARY KEY,
    owner_id uuid NOT NULL REFERENCES shop.wallets,
    key text NOT NULL,
    amount bigint NOT NULL CHECK (amount BETWEEN 1 AND 100000000),
    currency text NOT NULL CHECK (currency = 'USD'),
    provider text NOT NULL CHECK (provider = 'mock'),
    payment_id text,
    created_at timestamptz NOT NULL,
    status text NOT NULL CHECK (status IN ('pending', 'credited', 'rejected')),
    CHECK (status = 'pending' OR payment_id IS NOT NULL),
    UNIQUE (owner_id, key),
    UNIQUE (provider, payment_id),
    UNIQUE (id, owner_id, provider, payment_id)
);
CREATE INDEX topups_history ON shop.topups (owner_id, created_at, id);
CREATE INDEX topups_pending ON shop.topups (created_at, id) WHERE status = 'pending';

CREATE TABLE shop.orders (
    id uuid PRIMARY KEY,
    owner_id uuid NOT NULL REFERENCES shop.wallets,
    price bigint NOT NULL CHECK (price BETWEEN 1 AND 100000000),
    status text NOT NULL CHECK (status IN ('unpaid', 'paid')),
    UNIQUE (id, owner_id)
);
CREATE INDEX orders_owner ON shop.orders (owner_id, id);

CREATE TABLE shop.attempts (
    id uuid PRIMARY KEY,
    owner_id uuid NOT NULL,
    order_id uuid NOT NULL,
    key text NOT NULL,
    decided_at timestamptz NOT NULL,
    outcome text NOT NULL CHECK (outcome IN ('paid', 'insufficient', 'already_paid')),
    FOREIGN KEY (order_id, owner_id) REFERENCES shop.orders (id, owner_id),
    UNIQUE (owner_id, key),
    UNIQUE (id, order_id, owner_id)
);
CREATE UNIQUE INDEX attempts_paid ON shop.attempts (order_id) WHERE outcome = 'paid';

-- Факты оператора могут расходиться с локальными данными.
CREATE TABLE shop.inbox (
    id uuid PRIMARY KEY,
    provider text NOT NULL CHECK (provider = 'mock'),
    event_id text NOT NULL,
    received_at timestamptz NOT NULL,
    signed_at timestamptz NOT NULL,
    facts jsonb NOT NULL,
    body_sha256 bytea NOT NULL CHECK (octet_length(body_sha256) = 32),
    next_try_at timestamptz NOT NULL,
    tries integer NOT NULL DEFAULT 0 CHECK (tries >= 0),
    result text CHECK (result IN ('credited', 'rejected', 'pending', 'duplicate', 'conflict')),
    processed_at timestamptz,
    CHECK ((result IS NULL) = (processed_at IS NULL)),
    UNIQUE (provider, event_id)
);
CREATE INDEX inbox_ready ON shop.inbox (next_try_at, id) WHERE processed_at IS NULL;

CREATE TABLE shop.issues (
    id uuid PRIMARY KEY,
    topup_id uuid REFERENCES shop.topups,
    provider text NOT NULL CHECK (provider = 'mock'),
    payment_id text,
    claimed_ref uuid,
    event_id text,
    reason text NOT NULL CHECK (btrim(reason) <> ''),
    created_at timestamptz NOT NULL,
    next_try_at timestamptz,
    resolved_at timestamptz
);
CREATE INDEX issues_ready ON shop.issues (next_try_at, id) WHERE resolved_at IS NULL;
CREATE INDEX issues_open ON shop.issues (topup_id) WHERE resolved_at IS NULL;

CREATE TABLE shop.runs (
    id uuid PRIMARY KEY,
    trigger_kind text NOT NULL CHECK (trigger_kind IN ('startup', 'timer', 'manual')),
    started_at timestamptz NOT NULL,
    finished_at timestamptz,
    status text NOT NULL CHECK (status IN ('running', 'success', 'partial', 'error')),
    interrupted boolean NOT NULL DEFAULT false,
    reason text CHECK (btrim(reason) <> ''),
    retry_after_at timestamptz,
    CHECK ((status = 'running') = (finished_at IS NULL)),
    CHECK (status <> 'running' OR NOT interrupted),
    CHECK ((status IN ('running', 'success') AND NOT interrupted) OR reason IS NOT NULL)
);
CREATE UNIQUE INDEX runs_active ON shop.runs (status) WHERE status = 'running';

CREATE TABLE shop.run_items (
    run_id uuid NOT NULL REFERENCES shop.runs,
    topup_id uuid NOT NULL REFERENCES shop.topups,
    position integer NOT NULL CHECK (position > 0),
    result text NOT NULL CHECK (result IN ('todo', 'checked', 'problem')),
    reason text CHECK (btrim(reason) <> ''),
    checked_at timestamptz,
    PRIMARY KEY (run_id, topup_id),
    UNIQUE (run_id, position),
    CHECK ((result = 'checked') = (checked_at IS NOT NULL)),
    CHECK (result <> 'problem' OR reason IS NOT NULL)
);
CREATE INDEX run_items_todo ON shop.run_items (run_id, topup_id) WHERE result = 'todo';

CREATE TABLE shop.ledger (
    id uuid PRIMARY KEY,
    owner_id uuid NOT NULL REFERENCES shop.wallets,
    delta bigint NOT NULL,
    posted_at timestamptz NOT NULL,
    source text NOT NULL,
    topup_id uuid UNIQUE,
    provider text,
    payment_id text,
    order_id uuid UNIQUE,
    attempt_id uuid UNIQUE,
    inbox_id uuid UNIQUE REFERENCES shop.inbox,
    run_id uuid,
    UNIQUE (provider, payment_id),
    FOREIGN KEY (topup_id, owner_id, provider, payment_id)
        REFERENCES shop.topups (id, owner_id, provider, payment_id),
    FOREIGN KEY (order_id, owner_id) REFERENCES shop.orders (id, owner_id),
    FOREIGN KEY (attempt_id, order_id, owner_id) REFERENCES shop.attempts (id, order_id, owner_id),
    FOREIGN KEY (run_id, topup_id) REFERENCES shop.run_items (run_id, topup_id),
    CONSTRAINT ledger_shape CHECK (
        (source = 'order' AND delta BETWEEN -100000000 AND -1
            AND order_id IS NOT NULL AND attempt_id IS NOT NULL
            AND topup_id IS NULL AND provider IS NULL AND payment_id IS NULL
            AND inbox_id IS NULL AND run_id IS NULL)
        OR
        (delta BETWEEN 1 AND 100000000
            AND order_id IS NULL AND attempt_id IS NULL
            AND topup_id IS NOT NULL AND provider IS NOT NULL AND payment_id IS NOT NULL
            AND ((source = 'webhook' AND inbox_id IS NOT NULL AND run_id IS NULL)
              OR (source = 'reconciliation' AND inbox_id IS NULL AND run_id IS NOT NULL)))
    )
);
CREATE INDEX ledger_history ON shop.ledger (owner_id, posted_at, id);
CREATE INDEX ledger_recoveries ON shop.ledger (run_id, topup_id) WHERE run_id IS NOT NULL;

GRANT SELECT ON ALL TABLES IN SCHEMA shop TO shop_app;
GRANT INSERT ON shop.topups, shop.attempts, shop.inbox, shop.issues,
                shop.runs, shop.run_items, shop.ledger TO shop_app;
GRANT UPDATE (balance) ON shop.wallets TO shop_app;
GRANT UPDATE (status) ON shop.orders TO shop_app;
GRANT UPDATE (payment_id, status) ON shop.topups TO shop_app;
GRANT UPDATE (next_try_at, tries, result, processed_at) ON shop.inbox TO shop_app;
GRANT UPDATE (next_try_at, resolved_at) ON shop.issues TO shop_app;
GRANT UPDATE (finished_at, status, interrupted, reason, retry_after_at) ON shop.runs TO shop_app;
GRANT UPDATE (result, reason, checked_at) ON shop.run_items TO shop_app;

RESET ROLE;
