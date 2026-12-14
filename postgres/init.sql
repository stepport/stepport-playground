-- Run once in the disposable payments database, never against shared state.
\getenv writer_password WRITER_PASSWORD
\getenv reader_password READER_PASSWORD
CREATE ROLE payment_writer LOGIN PASSWORD :'writer_password';
CREATE ROLE payment_reader LOGIN PASSWORD :'reader_password';

CREATE SCHEMA playground;
CREATE TABLE playground.payment_creations (
    id uuid PRIMARY KEY,
    customer_id uuid NOT NULL,
    amount bigint NOT NULL CHECK (amount > 0),
    currency text NOT NULL CHECK (currency = 'BRL'),
    status text NOT NULL CHECK (status IN ('AUTHORIZED', 'DECLINED'))
);

REVOKE ALL ON DATABASE payments FROM PUBLIC;
GRANT CONNECT ON DATABASE payments TO payment_writer, payment_reader;
GRANT USAGE ON SCHEMA playground TO payment_writer, payment_reader;
GRANT INSERT ON playground.payment_creations TO payment_writer;
GRANT SELECT ON playground.payment_creations TO payment_reader;
