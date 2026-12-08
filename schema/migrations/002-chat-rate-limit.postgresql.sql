-- Migration 002 for PostgreSQL: a rate limit for chat apart from mail.
--
-- Run it after 001, with the server and the worker stopped:
--
--     psql -v ON_ERROR_STOP=1 -f 002-chat-rate-limit.postgresql.sql "$WEBMAIL_DSN"
--
-- federation_inbox gets a kind, 'mail' or 'chat', so that chat envelopes
-- count against their own limit (RFC 14.8, ADR 24). Rows already there were
-- all counted as mail and keep that kind. No data is dropped.

BEGIN;

ALTER TABLE "federation_inbox" ADD COLUMN "kind" varchar(16) NOT NULL DEFAULT 'mail';
CREATE INDEX "sender_kind_received" ON "federation_inbox" ("sender_domain", "kind", "received_at");

COMMIT;
