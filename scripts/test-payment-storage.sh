#!/bin/sh
# Только PostgreSQL и тесты магазина, без публикации портов.
set +x
set -eu
cd "$(dirname "$0")/.."
root=$PWD
project="payment_storage_$(openssl rand -hex 8)"
tmp=$(mktemp -d)
export SHOP_PORT=0 MOCK_PORT=0
unset MOCK_DB_PASSWORD SHOP_DB_PASSWORD POSTGRES_PASSWORD SHOP_BUYER_TOKEN SHOP_OPS_TOKEN
unset MOCK_SERVICE_TOKEN MOCK_TEST_TOKEN MOCK_WEBHOOK_SECRET MOCK_TEST_MODE MOCK_WEBHOOK_URL

compose() {
    docker compose -p "$project" -f compose.yaml --env-file "$tmp/.env" "$@"
}

cleanup() {
    docker rm -f "$project" >/dev/null 2>&1 || true
    if [ -f "$tmp/.env" ]; then
        compose down -v
        rm -f "$tmp/.env"
    fi
    rmdir "$tmp"
    if docker image inspect "$project" >/dev/null 2>&1; then
        docker image rm "$project" >/dev/null
    fi
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
(cd "$tmp" && sh "$root/scripts/init-env.sh")
docker build --target source -t "$project" .
compose up --wait --wait-timeout 60 db
compose run --rm --no-deps -T migrate

compose exec -T db psql -X -U postgres -d payments -v ON_ERROR_STOP=1 <<'SQL'
SET ROLE shop_owner;
WITH buyers AS (
    INSERT INTO shop.wallets(owner_id) SELECT gen_random_uuid() FROM generate_series(1,12)
    RETURNING owner_id
)
INSERT INTO shop.orders(id,owner_id,price,status)
SELECT gen_random_uuid(), owner_id, 8000, 'unpaid' FROM buyers CROSS JOIN generate_series(1,2);

-- Ноль обновлённых строк без ошибки SQL после записи списания.
CREATE FUNCTION shop.skip_status() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT FROM shop.attempts WHERE order_id=NEW.id AND key='skip-status') THEN
        RETURN NULL;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER skip_status BEFORE UPDATE ON shop.orders
    FOR EACH ROW EXECUTE FUNCTION shop.skip_status();
SQL

PGPASSWORD=$(sed -n 's/^SHOP_DB_PASSWORD=//p' "$tmp/.env")
export PGPASSWORD
docker run --rm -d --name "$project" --network "${project}_default" \
    -e PGHOST=db -e PGPORT=5432 -e PGDATABASE=payments -e PGUSER=shop_app -e PGPASSWORD \
    -e SHOP_TEST_DB=1 -e PAYMENT_TEST_DB=1 "$project" sleep 600 >/dev/null
docker exec "$project" go test -c -o /tmp/shop.test ./internal/shop
docker exec "$project" /tmp/shop.test -test.timeout=60s -test.v -test.shuffle=on -test.run='^TestPaymentStorage'

# Изменение цены только на стенде. Повтор в новом процессе должен вернуть сумму движения.
compose exec -T db psql -X -U postgres -d payments -v ON_ERROR_STOP=1 <<'SQL'
SET ROLE shop_owner;
UPDATE shop.orders SET price=1234 WHERE owner_id IN (SELECT owner_id FROM shop.attempts WHERE key='lost-paid');
SQL
docker exec "$project" /tmp/shop.test -test.timeout=30s -test.v -test.run='^TestPaymentAfterRestart$'
