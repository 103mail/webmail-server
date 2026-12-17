-- Migration 004 for PostgreSQL: categories and an assignee on tasks (RFC 16.3).
--
-- Run it after 003, with the server and the worker stopped:
--
--     psql -v ON_ERROR_STOP=1 -f 004-task-categories-and-assignee.postgresql.sql "$WEBMAIL_DSN"
--
-- Every task revision gets its categories, a JSON array that is empty for
-- the revisions already there, and the member it is assigned to, which is
-- none for them. No data is dropped.

BEGIN;

ALTER TABLE "g_task_revision" ADD COLUMN "categories" text NOT NULL DEFAULT '[]';
ALTER TABLE "g_task_revision" ADD COLUMN "assignee" varchar(255);

COMMIT;
