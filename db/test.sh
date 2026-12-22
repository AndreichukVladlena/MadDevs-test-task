#!/bin/sh
set +x
set -eu
cd "$(dirname "$0")"
: "${PGHOST:?}" "${PGPORT:?}" "${PGDATABASE:?}" "${PGUSER:?}" "${PGPASSWORD:?}"
: "${SHOP_DB_PASSWORD:?}" "${MOCK_DB_PASSWORD:?}"

# Отдельные подключения проверяют в том числе пароли и search_path при входе.
check_login() {
    psql -X -w -q -v ON_ERROR_STOP=1 -f tests/login.sql
}
PGUSER=shop_app PGPASSWORD="$SHOP_DB_PASSWORD" check_login
PGUSER=mock_app PGPASSWORD="$MOCK_DB_PASSWORD" check_login
psql -X -w -q -v ON_ERROR_STOP=1 -f tests/storage.sql
echo 'Проверены роли, A02, ограничения, повтор миграций и откат тестовых данных.'
