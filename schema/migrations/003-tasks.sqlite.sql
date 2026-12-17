-- Migration 003 for SQLite: tasks (ADR 25, RFC 16).
--
-- Run it after 002, with the server and the worker stopped:
--
--     sqlite3 webmail.db < 003-tasks.sqlite.sql
--
-- Adds the canonical tables of lists and tasks (g_task_list,
-- g_task_list_revision, g_task_list_member, g_task, g_task_revision), the
-- per-customer projections (task_list, task_group, task) and the change feed
-- clients sync by (task_change). customer gets default_task_list_id and
-- domain gets has_tasks, and every peer's
-- descriptor is marked stale so that the next contact fetches it again and
-- learns whether the peer does tasks. No data is dropped.

BEGIN;

-- Modified table: customer
ALTER TABLE "customer" ADD COLUMN "default_task_list_id" bigint;

-- Modified table: domain
ALTER TABLE "domain" ADD COLUMN "has_tasks" boolean NOT NULL DEFAULT 0;

-- New table: g_task_list
CREATE TABLE "g_task_list" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "federation_id" varchar(36) NOT NULL UNIQUE,
    "owner_email" varchar(255) NOT NULL,
    "owner_name" varchar(255) NOT NULL DEFAULT '',
    "created_at" timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- New table: g_task_list_revision
CREATE TABLE "g_task_list_revision" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "g_task_list_id" bigint NOT NULL,
    "revision" integer NOT NULL,
    "status" varchar(16) NOT NULL DEFAULT 'active',
    "name" varchar(255) NOT NULL,
    "changed_at" timestamp NOT NULL,
    "created_at" timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT "fk_g_task_list_revision_g_task_list_id" FOREIGN KEY ("g_task_list_id") REFERENCES "g_task_list" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "task_list_revision" ON "g_task_list_revision" ("g_task_list_id", "revision");

-- New table: g_task_list_member
CREATE TABLE "g_task_list_member" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "g_task_list_revision_id" bigint NOT NULL,
    "email" varchar(255) NOT NULL,
    CONSTRAINT "fk_g_task_list_member_g_task_list_revision_id" FOREIGN KEY ("g_task_list_revision_id") REFERENCES "g_task_list_revision" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "task_list_revision_email" ON "g_task_list_member" ("g_task_list_revision_id", "email");
CREATE INDEX "task_list_member_email" ON "g_task_list_member" ("email");

-- New table: g_task
CREATE TABLE "g_task" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "federation_id" varchar(36) NOT NULL UNIQUE,
    "g_task_list_id" bigint NOT NULL,
    "created_by" varchar(255) NOT NULL,
    "created_at" timestamp NOT NULL,
    CONSTRAINT "fk_g_task_g_task_list_id" FOREIGN KEY ("g_task_list_id") REFERENCES "g_task_list" ("id") ON DELETE CASCADE
);
CREATE INDEX "task_g_task_list_id" ON "g_task" ("g_task_list_id");

-- New table: g_task_revision
CREATE TABLE "g_task_revision" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "g_task_id" bigint NOT NULL,
    "revision_id" varchar(36) NOT NULL UNIQUE,
    "status" varchar(16) NOT NULL DEFAULT 'active',
    "title" varchar(255) NOT NULL,
    "notes" text NOT NULL,
    "is_important" boolean NOT NULL DEFAULT 0,
    "is_done" boolean NOT NULL DEFAULT 0,
    "done_at" timestamp,
    "due_date" varchar(10),
    "repeat" text,
    "steps" text NOT NULL,
    "position" double precision NOT NULL DEFAULT 0,
    "changed_at" varchar(24) NOT NULL,
    "changed_by" varchar(255) NOT NULL,
    "created_at" timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT "fk_g_task_revision_g_task_id" FOREIGN KEY ("g_task_id") REFERENCES "g_task" ("id") ON DELETE CASCADE
);
CREATE INDEX "task_revision_g_task_id" ON "g_task_revision" ("g_task_id");

-- New table: task
CREATE TABLE "task" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "customer_id" bigint NOT NULL,
    "mailbox_id" bigint NOT NULL,
    "g_task_id" bigint NOT NULL,
    "my_day" varchar(10),
    "my_day_at" timestamp,
    "remind_at" timestamp,
    "reminded_at" timestamp,
    CONSTRAINT "fk_task_customer_id" FOREIGN KEY ("customer_id") REFERENCES "customer" ("id") ON DELETE CASCADE,
    CONSTRAINT "fk_task_mailbox_id" FOREIGN KEY ("mailbox_id") REFERENCES "mailbox" ("id") ON DELETE CASCADE,
    CONSTRAINT "fk_task_g_task_id" FOREIGN KEY ("g_task_id") REFERENCES "g_task" ("id") ON DELETE CASCADE
);
CREATE INDEX "task_customer_id" ON "task" ("customer_id");
CREATE UNIQUE INDEX "mailbox_task" ON "task" ("mailbox_id", "g_task_id");

-- New table: task_change
CREATE TABLE "task_change" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "customer_id" bigint NOT NULL,
    "entity" varchar(8) NOT NULL,
    "ref_id" bigint NOT NULL,
    "created_at" timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT "fk_task_change_customer_id" FOREIGN KEY ("customer_id") REFERENCES "customer" ("id") ON DELETE CASCADE
);
CREATE INDEX "task_change_customer" ON "task_change" ("customer_id", "id");

-- New table: task_group
CREATE TABLE "task_group" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "customer_id" bigint NOT NULL,
    "name" varchar(255) NOT NULL,
    "position" double precision NOT NULL DEFAULT 0,
    "collapsed" boolean NOT NULL DEFAULT 0,
    "created_at" timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
    "deleted_at" timestamp,
    CONSTRAINT "fk_task_group_customer_id" FOREIGN KEY ("customer_id") REFERENCES "customer" ("id") ON DELETE CASCADE
);
CREATE INDEX "task_group_customer_id" ON "task_group" ("customer_id");

-- New table: task_list
CREATE TABLE "task_list" (
    "id" INTEGER PRIMARY KEY AUTOINCREMENT,
    "customer_id" bigint NOT NULL,
    "mailbox_id" bigint NOT NULL,
    "g_task_list_id" bigint NOT NULL,
    "task_group_id" bigint,
    "position" double precision NOT NULL DEFAULT 0,
    "theme" integer NOT NULL DEFAULT 0,
    "sort_by" varchar(16) NOT NULL DEFAULT '',
    "sort_reverse" boolean NOT NULL DEFAULT 0,
    "hide_completed" boolean NOT NULL DEFAULT 0,
    "created_at" timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
    "deleted_at" timestamp,
    CONSTRAINT "fk_task_list_customer_id" FOREIGN KEY ("customer_id") REFERENCES "customer" ("id") ON DELETE CASCADE,
    CONSTRAINT "fk_task_list_mailbox_id" FOREIGN KEY ("mailbox_id") REFERENCES "mailbox" ("id") ON DELETE CASCADE,
    CONSTRAINT "fk_task_list_g_task_list_id" FOREIGN KEY ("g_task_list_id") REFERENCES "g_task_list" ("id") ON DELETE CASCADE,
    CONSTRAINT "fk_task_list_task_group_id" FOREIGN KEY ("task_group_id") REFERENCES "task_group" ("id") ON DELETE SET NULL
);
CREATE INDEX "task_list_customer_id" ON "task_list" ("customer_id");
CREATE INDEX "task_list_g_task_list_id" ON "task_list" ("g_task_list_id");
CREATE UNIQUE INDEX "mailbox_task_list" ON "task_list" ("mailbox_id", "g_task_list_id");

UPDATE "domain" SET "discovered_at" = NULL WHERE "is_local" = 0;

COMMIT;
