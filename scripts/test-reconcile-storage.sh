#!/bin/sh
# Отдельные проект, том и пароли. Приложения не запускаются.
set +x
set -eu
cd "$(dirname "$0")/.."
root=$PWD
project="reconcile_storage_$(openssl rand -hex 8)"
tmp=$(mktemp -d)
export SHOP_PORT=0 MOCK_PORT=0
unset MOCK_DB_PASSWORD SHOP_DB_PASSWORD POSTGRES_PASSWORD SHOP_BUYER_TOKEN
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

PGPASSWORD=$(sed -n 's/^SHOP_DB_PASSWORD=//p' "$tmp/.env")
export PGPASSWORD
docker run --rm -d --name "$project" --network "${project}_default" \
    -e PGHOST=db -e PGPORT=5432 -e PGDATABASE=payments -e PGUSER=shop_app -e PGPASSWORD \
    -e SHOP_TEST_DB=1 -e RECONCILE_TEST_DB=1 "$project" sleep 600 >/dev/null
docker exec "$project" go test -c -o /tmp/shop.test ./internal/shop

# Сверка видит все кошельки и историю. Каждый сценарий начинает с пустой схемы данных.
tests=$(docker exec "$project" /tmp/shop.test -test.list '^TestReconcileStorage')
test -n "$tests"
for test_name in $tests; do
    compose exec -T db psql -X -q -U postgres -d payments -v ON_ERROR_STOP=1 <<'SQL'
SET ROLE shop_owner;
TRUNCATE shop.wallets, shop.inbox, shop.issues, shop.runs, shop.run_items,
    shop.ledger, shop.topups, shop.orders, shop.attempts;
INSERT INTO shop.wallets(owner_id) SELECT gen_random_uuid() FROM generate_series(1,4);
SQL
    docker exec "$project" /tmp/shop.test -test.timeout=30s -test.v -test.run="^${test_name}$"
done
