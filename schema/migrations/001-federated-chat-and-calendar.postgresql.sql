-- Migration 001 for PostgreSQL: federated chat and calendar.
--
-- Brings a database created from the schema before d5f6a20 up to the schema
-- of 6d64111 (chat federation, RFC 14 and ADR 23; calendar federation, RFC 15
-- and ADR 22). Run it once, as the owner of the tables, with the server and
-- the worker stopped:
--
--     psql -v ON_ERROR_STOP=1 -f 001-federated-chat-and-calendar.postgresql.sql "$WEBMAIL_DSN"
--
-- It runs in one transaction, so a failure leaves the database as it was.
--
-- DATA IT DROPS. Meetings change shape from rows with times to a stack of
-- revisions, and converting the old rows belongs to the M2 rehearsal (ADR 22),
-- so this deletes every meeting and everything hanging off one:
--
--   - g_meeting, g_schedule, g_attendee, g_document: every meeting, series,
--     attendee list and document record;
--   - meeting, schedule: every customer's copy of them and their answers;
--   - reminder_event: every row, since each points at a meeting.
--
-- The document files under the data directory's documents/ are not touched;
-- the rows that named them are gone. Chat, mail and everything else are kept.
-- Take a dump first if the meetings matter: pg_dump -t 'g_meeting' -t
-- 'g_schedule' -t 'g_attendee' -t 'g_document' -t 'meeting' -t 'schedule'
-- -t 'reminder_event'.
--
-- dbml-tools migrate drafted this from the two DBML files; it was then edited
-- by hand, because the draft adds a NOT NULL column to g_meeting without a
-- default, misses the new default on organizer_name, and creates the new
-- tables without their foreign keys. Recreating the meeting tables instead
-- gives them exactly the columns, in the order, that a new database has.

BEGIN;

-- The extensions a peer's descriptor advertises (RFC 14.1, 15.1). Every
-- peer starts without them, so its cached descriptor is marked stale: the
-- next contact fetches it again, as the daily refresh would (RFC 4.3), rather
-- than refusing chat and meetings to it for up to a day. The pinned key stays.
ALTER TABLE "domain" ADD COLUMN "has_chat" boolean NOT NULL DEFAULT FALSE;
ALTER TABLE "domain" ADD COLUMN "has_calendar" boolean NOT NULL DEFAULT FALSE;
UPDATE "domain" SET "discovered_at" = NULL WHERE "is_local" = FALSE;

-- Chats and their messages get the id they are known by across Domains
-- (RFC 14.2). Existing ones keep none until they are next federated; the
-- server gives a chat one when it first needs it.
ALTER TABLE "g_chat" ADD COLUMN "federation_id" varchar(36) UNIQUE;
CREATE INDEX "g_chat_federation_id" ON "g_chat" ("federation_id");
ALTER TABLE "g_chat_message" ADD COLUMN "federation_id" varchar(36) UNIQUE;
CREATE INDEX "g_chat_message_federation_id" ON "g_chat_message" ("federation_id");

-- Meetings: drop the old tables with their data, see above.
DELETE FROM "reminder_event";
ALTER TABLE "reminder_event" DROP CONSTRAINT "fk_reminder_event_g_meeting_id";
DROP TABLE "meeting", "schedule", "g_attendee", "g_document", "g_meeting", "g_schedule";

CREATE TABLE "g_meeting" (
    "id" BIGSERIAL PRIMARY KEY,
    "federation_id" varchar(36) NOT NULL UNIQUE,
    "organizer_email" varchar(255) NOT NULL,
    "organizer_name" varchar(255) NOT NULL DEFAULT '',
    "created_at" timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX "g_meeting_federation_id" ON "g_meeting" ("federation_id");

CREATE TABLE "g_meeting_revision" (
    "id" BIGSERIAL PRIMARY KEY,
    "g_meeting_id" bigint NOT NULL,
    "revision" integer NOT NULL,
    "status" varchar(16) NOT NULL DEFAULT 'confirmed',
    "title" varchar(255) NOT NULL,
    "description" text NOT NULL,
    "description_html" text,
    "start_time" timestamp NOT NULL,
    "end_time" timestamp NOT NULL,
    "time_zone" varchar(255) NOT NULL,
    "is_all_day" boolean NOT NULL DEFAULT FALSE,
    "repeat" text,
    "overrides" text,
    "first_start" timestamp NOT NULL,
    "last_end" timestamp,
    "changed_at" timestamp NOT NULL,
    "created_at" timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX "meeting_revision" ON "g_meeting_revision" ("g_meeting_id", "revision");
CREATE INDEX "first_start" ON "g_meeting_revision" ("first_start");

CREATE TABLE "g_meeting_attendee" (
    "id" BIGSERIAL PRIMARY KEY,
    "g_meeting_revision_id" bigint NOT NULL,
    "email" varchar(255) NOT NULL
);
CREATE UNIQUE INDEX "revision_email" ON "g_meeting_attendee" ("g_meeting_revision_id", "email");
CREATE INDEX "email" ON "g_meeting_attendee" ("email");

CREATE TABLE "g_meeting_rsvp" (
    "id" BIGSERIAL PRIMARY KEY,
    "g_meeting_id" bigint NOT NULL,
    "email" varchar(255) NOT NULL,
    "will_attend" "will_attend" NOT NULL,
    "revision" integer NOT NULL,
    "occurrence" varchar(32),
    "answered_at" timestamp NOT NULL,
    "created_at" timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX "meeting_email" ON "g_meeting_rsvp" ("g_meeting_id", "email");

CREATE TABLE "g_meeting_document" (
    "id" BIGSERIAL PRIMARY KEY,
    "g_meeting_revision_id" bigint NOT NULL,
    "federation_id" varchar(36) NOT NULL,
    "file_name" varchar(255) NOT NULL,
    "mime_type" varchar(255) NOT NULL,
    "file_size" integer NOT NULL,
    "hash_md5" varchar(255) NOT NULL,
    "hash_sha256" varchar(64) NOT NULL
);
CREATE INDEX "g_meeting_revision_id" ON "g_meeting_document" ("g_meeting_revision_id");

CREATE TABLE "meeting" (
    "id" BIGSERIAL PRIMARY KEY,
    "customer_id" bigint NOT NULL,
    "g_meeting_id" bigint NOT NULL,
    "mailbox_id" bigint NOT NULL,
    "seen_revision" integer NOT NULL DEFAULT 0,
    "deleted_at" timestamp
);
CREATE INDEX "meeting_customer_id" ON "meeting" ("customer_id");
CREATE INDEX "meeting_g_meeting_id" ON "meeting" ("g_meeting_id");
CREATE INDEX "meeting_mailbox_id" ON "meeting" ("mailbox_id");
CREATE UNIQUE INDEX "mailbox_meeting" ON "meeting" ("mailbox_id", "g_meeting_id");

ALTER TABLE "g_meeting_attendee" ADD CONSTRAINT "fk_g_meeting_attendee_g_meeting_revision_id" FOREIGN KEY ("g_meeting_revision_id") REFERENCES "g_meeting_revision" ("id") ON DELETE CASCADE;
ALTER TABLE "g_meeting_document" ADD CONSTRAINT "fk_g_meeting_document_g_meeting_revision_id" FOREIGN KEY ("g_meeting_revision_id") REFERENCES "g_meeting_revision" ("id") ON DELETE CASCADE;
ALTER TABLE "g_meeting_rsvp" ADD CONSTRAINT "fk_g_meeting_rsvp_g_meeting_id" FOREIGN KEY ("g_meeting_id") REFERENCES "g_meeting" ("id") ON DELETE CASCADE;
ALTER TABLE "g_meeting_revision" ADD CONSTRAINT "fk_g_meeting_revision_g_meeting_id" FOREIGN KEY ("g_meeting_id") REFERENCES "g_meeting" ("id") ON DELETE CASCADE;
ALTER TABLE "meeting" ADD CONSTRAINT "fk_meeting_customer_id" FOREIGN KEY ("customer_id") REFERENCES "customer" ("id") ON DELETE CASCADE;
ALTER TABLE "meeting" ADD CONSTRAINT "fk_meeting_mailbox_id" FOREIGN KEY ("mailbox_id") REFERENCES "mailbox" ("id") ON DELETE CASCADE;
ALTER TABLE "meeting" ADD CONSTRAINT "fk_meeting_g_meeting_id" FOREIGN KEY ("g_meeting_id") REFERENCES "g_meeting" ("id") ON DELETE CASCADE;
ALTER TABLE "reminder_event" ADD CONSTRAINT "fk_reminder_event_g_meeting_id" FOREIGN KEY ("g_meeting_id") REFERENCES "g_meeting" ("id") ON DELETE CASCADE;

COMMIT;
