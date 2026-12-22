#!/bin/sh
set +x
set -eu
cd "$(dirname "$0")"
. ./check-env.sh

# Несуществующий сокет исключает изменения в БД даже при поломке проверки.
# Ошибка подключения psql не должна засчитываться как отказ по конфигурации.
expect_duplicate_rejected() {
    code=0
    PGHOST=/dev/null sh ./migrate.sh >/dev/null 2>&1 || code=$?
    if [ "$code" -ne 64 ]; then
        echo "Мигратор не отклонил совпадение паролей $1 до подключения" >&2
        exit 1
    fi
}
SHOP_DB_PASSWORD="$PGPASSWORD" expect_duplicate_rejected postgres/shop_app
MOCK_DB_PASSWORD="$PGPASSWORD" expect_duplicate_rejected postgres/mock_app
MOCK_DB_PASSWORD="$SHOP_DB_PASSWORD" expect_duplicate_rejected shop_app/mock_app

# Отдельные подключения проверяют в том числе пароли и search_path при входе.
check_login() {
    psql -X -w -q -v ON_ERROR_STOP=1 -f tests/login.sql
}
PGUSER=shop_app PGPASSWORD="$SHOP_DB_PASSWORD" check_login
PGUSER=mock_app PGPASSWORD="$MOCK_DB_PASSWORD" check_login
psql -X -w -q -v ON_ERROR_STOP=1 -f tests/storage.sql
echo 'Проверены роли, A02, ограничения, повтор миграций и откат тестовых данных.'
