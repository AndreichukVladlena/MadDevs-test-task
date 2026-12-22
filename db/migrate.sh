#!/bin/sh
set +x
set -eu
cd "$(dirname "$0")"

: "${PGHOST:?}" "${PGPORT:?}" "${PGDATABASE:?}" "${PGUSER:?}" "${PGPASSWORD:?}"
: "${SHOP_DB_PASSWORD:?}" "${MOCK_DB_PASSWORD:?}"

# Ввод для \password построчный. printf — встроенная команда sh в Alpine.
case "$SHOP_DB_PASSWORD$MOCK_DB_PASSWORD" in
    *'
'*|*"$(printf '\r')"*) echo 'Пароли должны быть однострочными' >&2; exit 1 ;;
esac

# setsid отключает /dev/tty. psql читает команды из файла, пароли из канала.
printf '%s\n' "$SHOP_DB_PASSWORD" "$SHOP_DB_PASSWORD" "$MOCK_DB_PASSWORD" "$MOCK_DB_PASSWORD" |
    setsid psql -X -w -q -v ON_ERROR_STOP=1 -1 -f migrate.sql
