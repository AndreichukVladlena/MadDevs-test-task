SET LOCAL ROLE shop_owner;

ALTER TABLE shop.orders
    ALTER COLUMN id SET DEFAULT gen_random_uuid(),
    ALTER COLUMN status SET DEFAULT 'unpaid',
    ADD COLUMN name text NOT NULL DEFAULT 'Тестовый заказ'
        CHECK (char_length(name) BETWEEN 1 AND 120 AND btrim(name) <> '' AND name !~ '[[:cntrl:]]'),
    ADD COLUMN create_key uuid,
    ADD UNIQUE (owner_id, create_key),
    ADD COLUMN number bigint;

-- Сохраняем короткие номера A02 даже при разном физическом порядке строк после оплаты.
WITH numbered AS (
    SELECT id, 222220 + row_number() OVER (ORDER BY id) AS number FROM shop.orders
)
UPDATE shop.orders AS o SET number = n.number FROM numbered AS n WHERE o.id = n.id;

ALTER TABLE shop.orders ALTER COLUMN number SET NOT NULL, ADD UNIQUE (number);
ALTER TABLE shop.orders ALTER COLUMN number ADD GENERATED ALWAYS AS IDENTITY;
SELECT setval(pg_get_serial_sequence('shop.orders', 'number'), coalesce(max(number), 222220))
FROM shop.orders;

GRANT INSERT (owner_id, name, price, create_key) ON shop.orders TO shop_app;
RESET ROLE;
