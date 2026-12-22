# Подключается из migrate.sh и test.sh до первого обращения к PostgreSQL.
: "${PGHOST:?}" "${PGPORT:?}" "${PGDATABASE:?}" "${PGUSER:?}" "${PGPASSWORD:?}"
: "${SHOP_DB_PASSWORD:?}" "${MOCK_DB_PASSWORD:?}"

if [ "$PGPASSWORD" = "$SHOP_DB_PASSWORD" ] ||
   [ "$PGPASSWORD" = "$MOCK_DB_PASSWORD" ] ||
   [ "$SHOP_DB_PASSWORD" = "$MOCK_DB_PASSWORD" ]; then
    echo 'Пароли postgres, shop_app и mock_app должны различаться' >&2
    exit 64
fi

# Ввод для \password построчный.
case "$PGPASSWORD$SHOP_DB_PASSWORD$MOCK_DB_PASSWORD" in
    *'
'*|*"$(printf '\r')"*) echo 'Пароли должны быть однострочными' >&2; exit 64 ;;
esac
