-- Только выделенный кластер стенда. При конфликте имён прервать установку.
CREATE ROLE shop_owner NOLOGIN;
CREATE ROLE mock_owner NOLOGIN;
CREATE ROLE shop_app LOGIN NOINHERIT;
CREATE ROLE mock_app LOGIN NOINHERIT;

-- psql формирует SCRAM на клиенте. Не журналируем и сам верификатор.
SET LOCAL password_encryption = 'scram-sha-256';
SET LOCAL log_statement = 'none';
SET LOCAL log_min_duration_statement = -1;
SET LOCAL log_min_duration_sample = -1;
SET LOCAL log_transaction_sample_rate = 0;
SET LOCAL log_min_error_statement = 'panic';
\password shop_app
\password mock_app
SET LOCAL log_min_error_statement = DEFAULT;
SET LOCAL log_transaction_sample_rate = DEFAULT;
SET LOCAL log_min_duration_sample = DEFAULT;
SET LOCAL log_min_duration_statement = DEFAULT;
SET LOCAL log_statement = DEFAULT;

REVOKE ALL ON DATABASE :"DBNAME" FROM PUBLIC;
REVOKE ALL ON SCHEMA public FROM PUBLIC;
GRANT CONNECT ON DATABASE :"DBNAME" TO shop_app, mock_app;

CREATE SCHEMA shop AUTHORIZATION shop_owner;
CREATE SCHEMA mock AUTHORIZATION mock_owner;
GRANT USAGE ON SCHEMA shop TO shop_app;
GRANT USAGE ON SCHEMA mock TO mock_app;
ALTER ROLE shop_app IN DATABASE :"DBNAME" SET search_path = shop;
ALTER ROLE mock_app IN DATABASE :"DBNAME" SET search_path = mock;
