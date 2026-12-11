-- Isolate each Microbase instance with its own PostgreSQL role and database.
-- Update passwords to match your .env before first boot.

CREATE USER microbase_printer WITH PASSWORD 'printer_secret_change_me';
CREATE DATABASE microbase_printer OWNER microbase_printer;

CREATE USER microbase_initd WITH PASSWORD 'initd_secret_change_me';
CREATE DATABASE microbase_initd OWNER microbase_initd;

\connect microbase_printer
CREATE EXTENSION IF NOT EXISTS vector;

\connect microbase_initd
CREATE EXTENSION IF NOT EXISTS vector;
