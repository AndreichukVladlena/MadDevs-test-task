SET LOCAL ROLE shop_owner;

-- Ограничение оператора действует и на другие задачи той же очереди.
ALTER TABLE shop.issues
    ADD COLUMN tries integer NOT NULL DEFAULT 0 CHECK (tries >= 0),
    ADD COLUMN retry_after_at timestamptz;
CREATE INDEX issues_retry_after ON shop.issues (retry_after_at)
    WHERE retry_after_at IS NOT NULL;
GRANT UPDATE (tries, retry_after_at) ON shop.issues TO shop_app;

RESET ROLE;
