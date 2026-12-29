-- Одна транзакция (-1), в том числе при одновременном запуске двух миграторов.
SET LOCAL search_path = pg_catalog;
SELECT pg_advisory_xact_lock(435017, 1) AS locked \gset
SET LOCAL client_min_messages = warning;

CREATE TABLE IF NOT EXISTS public.schema_migrations (
    version integer PRIMARY KEY CHECK (version > 0),
    applied_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

DO $$
BEGIN
    IF (SELECT count(*) <> coalesce(max(version), 0) OR max(version) > 6
        FROM public.schema_migrations) THEN
        RAISE EXCEPTION 'Неизвестная или неполная история миграций';
    END IF;
END $$;

SELECT count(*) < 1 AS roles, count(*) < 2 AS shop,
       count(*) < 3 AS mock, count(*) < 4 AS demo, count(*) < 5 AS diagnostics,
       count(*) < 6 AS orders
FROM public.schema_migrations \gset

\if :roles
    \ir migrations/001_roles.sql
    INSERT INTO public.schema_migrations(version) VALUES (1);
\endif
\if :shop
    \ir migrations/002_shop.sql
    INSERT INTO public.schema_migrations(version) VALUES (2);
\endif
\if :mock
    \ir migrations/003_mock.sql
    INSERT INTO public.schema_migrations(version) VALUES (3);
\endif
\if :demo
    \ir migrations/004_demo.sql
    INSERT INTO public.schema_migrations(version) VALUES (4);
\endif
\if :diagnostics
    \ir migrations/005_diagnostics.sql
    INSERT INTO public.schema_migrations(version) VALUES (5);
\endif
\if :orders
    \ir migrations/006_orders.sql
    INSERT INTO public.schema_migrations(version) VALUES (6);
\endif
