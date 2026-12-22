#!/bin/sh
set -eu

umask 077
if ! mkdir .env.init-lock 2>/dev/null; then
    echo "Не удалось заблокировать .env для обновления (.env.init-lock)" >&2
    exit 1
fi
tmp=
trap 'if [ -n "$tmp" ]; then rm -f "$tmp"; fi; rmdir .env.init-lock' EXIT
trap 'exit 1' HUP INT TERM
if [ -L .env ] || { [ -e .env ] && [ ! -f .env ]; }; then
    echo "Ожидается обычный файл .env" >&2
    exit 1
fi

tmp=$(mktemp .env.XXXXXXXX)
if [ -f .env ]; then
    # Пароли на существующем томе сохраняем, даже если их нет в файле.
    secret_names="MOCK_SERVICE_TOKEN MOCK_TEST_TOKEN MOCK_WEBHOOK_SECRET"
else
    secret_names="POSTGRES_PASSWORD SHOP_DB_PASSWORD MOCK_DB_PASSWORD MOCK_SERVICE_TOKEN MOCK_TEST_TOKEN MOCK_WEBHOOK_SECRET"
fi

has_setting() {
    [ -f .env ] &&         grep -Eq "^[[:space:]]*(export[[:space:]]+)?$1([[:space:]]*[:=]|[[:space:]]*$)" .env
}
for name in $secret_names; do
    if ! has_setting "$name"; then
        secret=$(openssl rand -hex 32)
        [ "${#secret}" -eq 64 ]
        printf '%s=%s\n' "$name" "$secret" >> "$tmp"
    fi
done
if ! has_setting MOCK_TEST_MODE; then
    printf '%s\n' 'MOCK_TEST_MODE=false' >> "$tmp"
fi
if ! has_setting MOCK_WEBHOOK_URL; then
    printf '%s\n' 'MOCK_WEBHOOK_URL=http://shop:8080/webhooks/mock' >> "$tmp"
fi

if [ -f .env ]; then
    [ -s "$tmp" ] || exit 0
    upgraded=$(mktemp .env.XXXXXXXX)
    trap 'rm -f "$tmp" "$upgraded"; rmdir .env.init-lock' EXIT
    cat .env > "$upgraded"
    if [ -s .env ] && [ -n "$(tail -c 1 .env)" ]; then
        printf '\n' >> "$upgraded"
    fi
    cat "$tmp" >> "$upgraded"
    mv "$upgraded" .env
else
    ln "$tmp" .env || [ -f .env ]
fi
