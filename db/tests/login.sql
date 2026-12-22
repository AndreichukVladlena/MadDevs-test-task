BEGIN;
DO $$
DECLARE
    own text := split_part(current_user, '_', 1);
    other_schema text := CASE own WHEN 'shop' THEN 'mock' ELSE 'shop' END;
    other_table text := CASE own WHEN 'shop' THEN 'mock_payments' ELSE 'wallets' END;
BEGIN
    IF current_schema IS DISTINCT FROM own OR current_schemas(false) <> ARRAY[own]::name[]
       OR has_database_privilege(current_database(), 'CREATE, TEMP')
       OR has_schema_privilege(own, 'CREATE')
       OR has_schema_privilege('public', 'USAGE, CREATE')
       OR has_schema_privilege(other_schema, 'USAGE, CREATE')
       OR EXISTS (SELECT FROM pg_roles WHERE rolname = current_user
                  AND (rolsuper OR rolcreaterole OR rolcreatedb OR rolreplication OR rolbypassrls))
       OR EXISTS (SELECT FROM pg_roles WHERE rolname <> current_user AND pg_has_role(oid, 'MEMBER'))
    THEN
        RAISE EXCEPTION 'Лишние полномочия или неверный search_path у %', current_user;
    END IF;

    IF own = 'shop' THEN
        PERFORM 1 FROM wallets LIMIT 1;
    ELSE
        PERFORM 1 FROM mock_payments LIMIT 1;
    END IF;
    BEGIN
        EXECUTE format('SELECT 1 FROM %I.%I LIMIT 1', other_schema, other_table);
        RAISE EXCEPTION 'Доступ к чужой схеме у %', current_user;
    EXCEPTION WHEN insufficient_privilege THEN
        NULL;
    END;
END $$;
ROLLBACK;
