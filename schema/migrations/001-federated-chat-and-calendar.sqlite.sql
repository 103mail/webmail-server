-- Migration 001 for SQLite: federated chat and calendar.
--
-- Brings a database created from the schema before d5f6a20 up to the schema
-- of 6d64111 (chat federation, RFC 14 and ADR 23; calendar federation, RFC 15
-- and ADR 22). Run it once, with the server and the worker stopped and a copy
-- of the file kept:
--
--     sqlite3 webmail.db < 001-federated-chat-and-calendar.sqlite.sql
--
-- The changes run in one transaction, so a failure leaves the database as it
-- was. Foreign keys are switched off around it, as SQLite's own procedure for
-- rebuilding a table requires, and checked before the commit.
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
--
-- dbml-tools migrate drafted this from the two DBML files; it was then edited
-- by hand. SQLite cannot add a UNIQUE column or a NOT NULL one without a
-- default, so g_chat and g_chat_message are rebuilt with their rows and ids,
-- and the meeting tables, whose rows go anyway, are dropped and created anew.

PRAGMA foreign_keys = OFF;
BEGIN;

-- The extensions a peer's descriptor advertises (RFC 14.1, 15.1). Every
-- peer starts without them, so its cached descriptor is marked stale: the
-- next contact fetches it again, as the daily refresh would (RFC 4.3), rather
-- than refusing chat and meetings to it for up to a day. The pinned key stays.
ALTER TABLE "domain" ADD COLUMN "has_chat" boolean NOT NULL DEFAULT 0;
ALTER TABLE "domain" ADD COLUMN "has_calendar" boolean NOT NULL DEFAULT 0;
UPDATE "domain" SET "discovered_at" = NULL WHERE "is_local" = 0;

-- Chats and their messages get the id they are known by across Domains
-- (RFC 14.2). Existing ones keep none until they are next federated; the
-- server gives them one when it first needs it. Each table is rebuilt under a
-- new name and renamed back, which keeps the references to it intact, and
-- keeps its AUTOINCREMENT counter so a deleted id is never handed out again.
CREATE TABLE "g_chat_new" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "type" TEXT NOT NULL,
    "name" varchar(255),
    "created_by_email" varchar(255) NOT NULL,
    "created_at" timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
    "federation_id" varchar(36) UNIQUE
);
INSERT INTO "g_chat_new" ("id", "type", "name", "created_by_email", "created_at")
    SELECT "id", "type", "name", "created_by_email", "created_at" FROM "g_chat";
DELETE FROM "sqlite_sequence" WHERE "name" = 'g_chat_new';
INSERT INTO "sqlite_sequence" ("name", "seq") SELECT 'g_chat_new', "seq" FROM "sqlite_sequence" WHERE "name" = 'g_chat';
DROP TABLE "g_chat";
ALTER TABLE "g_chat_new" RENAME TO "g_chat";
CREATE INDEX "g_chat_federation_id" ON "g_chat" ("federation_id");

CREATE TABLE "g_chat_message_new" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "g_chat_id" bigint NOT NULL,
    "sender_email" varchar(255) NOT NULL,
    "sender_name" varchar(255) NOT NULL,
    "body" text NOT NULL,
    "body_html" text,
    "created_at" timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
    "edited_at" timestamp,
    "deleted_at" timestamp,
    "federation_id" varchar(36) UNIQUE,
    CONSTRAINT "fk_g_chat_message_g_chat_id" FOREIGN KEY ("g_chat_id") REFERENCES "g_chat" ("id") ON DELETE CASCADE
);
INSERT INTO "g_chat_message_new" ("id", "g_chat_id", "sender_email", "sender_name", "body", "body_html", "created_at", "edited_at", "deleted_at")
    SELECT "id", "g_chat_id", "sender_email", "sender_name", "body", "body_html", "created_at", "edited_at", "deleted_at" FROM "g_chat_message";
DELETE FROM "sqlite_sequence" WHERE "name" = 'g_chat_message_new';
INSERT INTO "sqlite_sequence" ("name", "seq") SELECT 'g_chat_message_new', "seq" FROM "sqlite_sequence" WHERE "name" = 'g_chat_message';
DROP TABLE "g_chat_message";
ALTER TABLE "g_chat_message_new" RENAME TO "g_chat_message";
CREATE INDEX "g_chat_message_g_chat_id" ON "g_chat_message" ("g_chat_id");
CREATE INDEX "g_chat_message_federation_id" ON "g_chat_message" ("federation_id");

-- Dropping the table dropped the triggers that keep its search index current
-- (search.sqlite.sql). The index itself kept its rows, as the ids did not
-- change; it is rebuilt anyway.
CREATE TRIGGER "g_chat_message_fts_insert" AFTER INSERT ON "g_chat_message" BEGIN
    INSERT INTO "g_chat_message_fts" ("rowid", "body", "sender_name") VALUES (new."id", new."body", new."sender_name");
END;
CREATE TRIGGER "g_chat_message_fts_delete" AFTER DELETE ON "g_chat_message" BEGIN
    INSERT INTO "g_chat_message_fts" ("g_chat_message_fts", "rowid", "body", "sender_name") VALUES ('delete', old."id", old."body", old."sender_name");
END;
CREATE TRIGGER "g_chat_message_fts_update" AFTER UPDATE OF "body", "sender_name" ON "g_chat_message" BEGIN
    INSERT INTO "g_chat_message_fts" ("g_chat_message_fts", "rowid", "body", "sender_name") VALUES ('delete', old."id", old."body", old."sender_name");
    INSERT INTO "g_chat_message_fts" ("rowid", "body", "sender_name") VALUES (new."id", new."body", new."sender_name");
END;
INSERT INTO "g_chat_message_fts" ("g_chat_message_fts") VALUES ('rebuild');

-- Meetings: drop the old tables with their data, see above.
DELETE FROM "reminder_event";
DROP TABLE "meeting";
DROP TABLE "schedule";
DROP TABLE "g_attendee";
DROP TABLE "g_document";
DROP TABLE "g_meeting";
DROP TABLE "g_schedule";

CREATE TABLE "g_meeting" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "federation_id" varchar(36) NOT NULL UNIQUE,
    "organizer_email" varchar(255) NOT NULL,
    "organizer_name" varchar(255) NOT NULL DEFAULT '',
    "created_at" timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX "g_meeting_federation_id" ON "g_meeting" ("federation_id");

CREATE TABLE "g_meeting_revision" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "g_meeting_id" bigint NOT NULL,
    "revision" integer NOT NULL,
    "status" varchar(16) NOT NULL DEFAULT 'confirmed',
    "title" varchar(255) NOT NULL,
    "description" text NOT NULL,
    "description_html" text,
    "start_time" timestamp NOT NULL,
    "end_time" timestamp NOT NULL,
    "time_zone" varchar(255) NOT NULL,
    "is_all_day" boolean NOT NULL DEFAULT 0,
    "repeat" text,
    "overrides" text,
    "first_start" timestamp NOT NULL,
    "last_end" timestamp,
    "changed_at" timestamp NOT NULL,
    "created_at" timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT "fk_g_meeting_revision_g_meeting_id" FOREIGN KEY ("g_meeting_id") REFERENCES "g_meeting" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "meeting_revision" ON "g_meeting_revision" ("g_meeting_id", "revision");
CREATE INDEX "first_start" ON "g_meeting_revision" ("first_start");

CREATE TABLE "g_meeting_attendee" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "g_meeting_revision_id" bigint NOT NULL,
    "email" varchar(255) NOT NULL,
    CONSTRAINT "fk_g_meeting_attendee_g_meeting_revision_id" FOREIGN KEY ("g_meeting_revision_id") REFERENCES "g_meeting_revision" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "revision_email" ON "g_meeting_attendee" ("g_meeting_revision_id", "email");
CREATE INDEX "email" ON "g_meeting_attendee" ("email");

CREATE TABLE "g_meeting_rsvp" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "g_meeting_id" bigint NOT NULL,
    "email" varchar(255) NOT NULL,
    "will_attend" TEXT NOT NULL,
    "revision" integer NOT NULL,
    "occurrence" varchar(32),
    "answered_at" timestamp NOT NULL,
    "created_at" timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT "fk_g_meeting_rsvp_g_meeting_id" FOREIGN KEY ("g_meeting_id") REFERENCES "g_meeting" ("id") ON DELETE CASCADE
);
CREATE INDEX "meeting_email" ON "g_meeting_rsvp" ("g_meeting_id", "email");

CREATE TABLE "g_meeting_document" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "g_meeting_revision_id" bigint NOT NULL,
    "federation_id" varchar(36) NOT NULL,
    "file_name" varchar(255) NOT NULL,
    "mime_type" varchar(255) NOT NULL,
    "file_size" integer NOT NULL,
    "hash_md5" varchar(255) NOT NULL,
    "hash_sha256" varchar(64) NOT NULL,
    CONSTRAINT "fk_g_meeting_document_g_meeting_revision_id" FOREIGN KEY ("g_meeting_revision_id") REFERENCES "g_meeting_revision" ("id") ON DELETE CASCADE
);
CREATE INDEX "g_meeting_revision_id" ON "g_meeting_document" ("g_meeting_revision_id");

CREATE TABLE "meeting" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "customer_id" bigint NOT NULL,
    "g_meeting_id" bigint NOT NULL,
    "mailbox_id" bigint NOT NULL,
    "seen_revision" integer NOT NULL DEFAULT 0,
    "deleted_at" timestamp,
    CONSTRAINT "fk_meeting_customer_id" FOREIGN KEY ("customer_id") REFERENCES "customer" ("id") ON DELETE CASCADE,
    CONSTRAINT "fk_meeting_mailbox_id" FOREIGN KEY ("mailbox_id") REFERENCES "mailbox" ("id") ON DELETE CASCADE,
    CONSTRAINT "fk_meeting_g_meeting_id" FOREIGN KEY ("g_meeting_id") REFERENCES "g_meeting" ("id") ON DELETE CASCADE
);
CREATE INDEX "meeting_customer_id" ON "meeting" ("customer_id");
CREATE INDEX "meeting_g_meeting_id" ON "meeting" ("g_meeting_id");
CREATE INDEX "meeting_mailbox_id" ON "meeting" ("mailbox_id");
CREATE UNIQUE INDEX "mailbox_meeting" ON "meeting" ("mailbox_id", "g_meeting_id");

-- Lists any row whose reference is broken, which would be a bug above.
PRAGMA foreign_key_check;
COMMIT;
PRAGMA foreign_keys = ON;
