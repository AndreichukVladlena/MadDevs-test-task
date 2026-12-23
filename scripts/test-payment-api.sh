#!/bin/sh
# Отдельные проект, том и пароли для PostgreSQL. HTTP оплаты проверяется с подставной командой.
set +x
set -eu
cd "$(dirname "$0")/.."
root=$PWD
project="shop_payment_api_$(openssl rand -hex 8)"
tmp=$(mktemp -d)
export SHOP_PORT=0 MOCK_PORT=0
unset MOCK_DB_PASSWORD SHOP_DB_PASSWORD POSTGRES_PASSWORD SHOP_BUYER_TOKEN
unset MOCK_SERVICE_TOKEN MOCK_TEST_TOKEN MOCK_WEBHOOK_SECRET MOCK_TEST_MODE MOCK_WEBHOOK_URL

compose() {
    docker compose -p "$project" -f compose.yaml --env-file "$tmp/.env" "$@"
}

cleanup() {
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
compose config --quiet
compose up --wait --wait-timeout 60 db
compose run --rm --no-deps -T migrate

PGPASSWORD=$(sed -n 's/^SHOP_DB_PASSWORD=//p' "$tmp/.env")
SHOP_API_FIXTURE_PASSWORD=$(sed -n 's/^POSTGRES_PASSWORD=//p' "$tmp/.env")
export PGPASSWORD SHOP_API_FIXTURE_PASSWORD
docker run --rm --network "${project}_default" \
    -e PGHOST=db -e PGPORT=5432 -e PGDATABASE=payments -e PGUSER=shop_app -e PGPASSWORD \
    -e SHOP_PAYMENT_API_TEST_DB=1 -e SHOP_API_FIXTURE_PASSWORD "$project" \
    sh -c 'go test -count=1 -v -run "^TestOrderPayment" ./internal/shopapi &&
        unset SHOP_PAYMENT_API_TEST_DB && go test -count=1 ./... && go vet ./...'
