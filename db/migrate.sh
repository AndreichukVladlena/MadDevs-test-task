#!/bin/sh
set +x
set -eu
cd "$(dirname "$0")"

. ./check-env.sh

# setsid отключает /dev/tty. psql читает команды из файла, пароли из канала.
# printf — встроенная команда sh в Alpine.
printf '%s\n' "$SHOP_DB_PASSWORD" "$SHOP_DB_PASSWORD" "$MOCK_DB_PASSWORD" "$MOCK_DB_PASSWORD" |
    setsid psql -X -w -q -v ON_ERROR_STOP=1 -1 -f migrate.sql
