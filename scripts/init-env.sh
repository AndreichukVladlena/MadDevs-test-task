#!/bin/sh
set -eu

if [ -L .env ] || { [ -e .env ] && [ ! -f .env ]; }; then
    echo "Ожидается обычный файл .env" >&2
    exit 1
fi
[ ! -f .env ] || exit 0

umask 077
tmp=$(mktemp .env.XXXXXXXX)
trap 'rm -f "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
for name in POSTGRES_PASSWORD SHOP_DB_PASSWORD MOCK_DB_PASSWORD; do
    password=$(openssl rand -hex 32)
    [ "${#password}" -eq 64 ]
    printf '%s=%s\n' "$name" "$password" >> "$tmp"
done
# Публикуем только готовый файл. Если другой запуск уже создал .env, сохраняем его.
ln "$tmp" .env || [ -f .env ]
