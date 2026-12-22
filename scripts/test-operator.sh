#!/bin/sh
# Отдельные проект, том и пароли. Приложения не запускаются.
set +x
set -eu
cd "$(dirname "$0")/.."
root=$PWD
project="operator_$(openssl rand -hex 8)"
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
compose up --wait --wait-timeout 60 db
compose run --rm --no-deps -T migrate

PGPASSWORD=$(sed -n 's/^MOCK_DB_PASSWORD=//p' "$tmp/.env")
export PGPASSWORD
docker run --rm --network "${project}_default" \
    -e PGHOST=db -e PGPORT=5432 -e PGDATABASE=payments -e PGUSER=mock_app -e PGPASSWORD \
    -e OPERATOR_TEST_DB=1 "$project" go test -p 1 -count=1 -v ./internal/app ./internal/operator
