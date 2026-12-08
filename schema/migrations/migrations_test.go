package migrations_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/103mail/webmail-server/internal/store"
	"github.com/103mail/webmail-server/internal/store/storetest"
	"github.com/103mail/webmail-server/schema"
)

// Given a database on the schema before chat and calendar federated, with
// chats, meetings and reminders in it, when migration 001 and every one after
// it run, then its schema is the one a new database gets, the chats are kept
// with their ids, and the meetings are gone.
func TestMigrations(t *testing.T) {
	ctx := context.Background()
	old := storetest.OpenEmpty(t)
	run(t, old, "testdata/before-001."+engineName(old)+".sql")
	exec(t, old, searchDDL(old))
	seedBefore001(t, old)

	scripts, err := filepath.Glob("[0-9][0-9][0-9]-*." + engineName(old) + ".sql")
	if err != nil || len(scripts) < 2 {
		t.Fatalf("migration scripts = %v, %v", scripts, err)
	}
	slices.Sort(scripts)
	for _, script := range scripts {
		run(t, old, script)
	}

	fresh := storetest.Open(t)
	got, want := describe(t, old), describe(t, fresh)
	for _, line := range diff(got, want) {
		t.Error(line)
	}

	for table, n := range map[string]int{
		"g_meeting": 0, "meeting": 0, "reminder_event": 0,
		"g_chat": 2, "g_chat_message": 2, "chat": 1,
	} {
		if got := count(t, old, table); got != n {
			t.Errorf("%s has %d rows after migrating, want %d", table, got, n)
		}
	}
	var body string
	var fedID sql.NullString
	if err := old.QueryRowContext(ctx,
		`SELECT "body", "federation_id" FROM "g_chat_message" WHERE "id" = 7`).Scan(&body, &fedID); err != nil {
		t.Fatalf("read a chat message kept by the migration: %v", err)
	}
	if body != "hello lighthouse" || fedID.Valid {
		t.Errorf("chat message 7 = %q, %v; want its body kept and no federation id yet", body, fedID)
	}
	var discovered sql.NullTime
	if err := old.QueryRowContext(ctx,
		`SELECT "discovered_at" FROM "domain" WHERE "name" = 'peer.test'`).Scan(&discovered); err != nil {
		t.Fatal(err)
	}
	if discovered.Valid {
		t.Error("a peer's descriptor is still fresh after migrating; it should be fetched again for has_chat and has_calendar")
	}

	// Ids are never handed out twice, even past a deleted last row, and the
	// search index follows the rebuilt table.
	id, err := store.Insert(ctx, old,
		`INSERT INTO "g_chat_message" ("g_chat_id", "sender_email", "sender_name", "body", "federation_id") `+
			`VALUES (1, 'a@example.com', 'A', 'beacon after migrating', '0190a000-0000-7000-8000-000000000001')`)
	if err != nil {
		t.Fatalf("write a chat message after migrating: %v", err)
	}
	if id <= 9 {
		t.Errorf("new chat message id = %d, want past 9, the highest ever used", id)
	}
	for word, want := range map[string]int{"lighthouse": 1, "beacon": 1} {
		if got := searchChat(t, old, word); got != want {
			t.Errorf("searching chat for %q finds %d messages, want %d", word, got, want)
		}
	}
	if _, err := old.ExecContext(ctx,
		`INSERT INTO "g_chat" ("type", "name", "created_by_email", "federation_id") VALUES ('group', 'x', 'a@example.com', ?), ('group', 'y', 'a@example.com', ?)`,
		"0190a000-0000-7000-8000-000000000002", "0190a000-0000-7000-8000-000000000002"); err == nil {
		t.Error("two chats took the same federation id; it should be unique")
	}
}

// seedBefore001 fills the old schema with a customer, a peer Domain, chats
// and a meeting with everything that hangs off one.
func seedBefore001(t *testing.T, db *store.DB) {
	t.Helper()
	exec(t, db, `
INSERT INTO "customer" ("id", "name") VALUES (1, 'Acme');
INSERT INTO "mailbox" ("id", "customer_id", "name", "color") VALUES (1, 1, 'Acme', 'blue');
INSERT INTO "domain" ("name", "is_local", "public_key", "discovered_at") VALUES ('peer.test', FALSE, 'key', '2026-10-01 00:00:00');
INSERT INTO "g_chat" ("id", "type", "name", "created_by_email") VALUES (1, 'group', 'Ops', 'a@example.com'), (2, 'direct', NULL, 'a@example.com');
INSERT INTO "g_chat_message" ("id", "g_chat_id", "sender_email", "sender_name", "body") VALUES
    (7, 1, 'a@example.com', 'A', 'hello lighthouse'),
    (8, 2, 'a@example.com', 'A', 'second'),
    (9, 2, 'a@example.com', 'A', 'deleted later');
DELETE FROM "g_chat_message" WHERE "id" = 9;
INSERT INTO "chat" ("customer_id", "mailbox_id", "g_chat_id", "last_read_message_id") VALUES (1, 1, 1, 7);
INSERT INTO "g_schedule" ("id", "start_time", "end_time", "time_zone", "repeat_rule", "recurrence_dates", "exception_dates", "repeat_rule_human_readable")
    VALUES (1, '2026-10-01 09:00:00', '2026-10-01 10:00:00', 'UTC', 'FREQ=WEEKLY', '', '', 'Weekly');
INSERT INTO "schedule" ("customer_id", "g_schedule_id", "mailbox_id") VALUES (1, 1, 1);
INSERT INTO "g_meeting" ("id", "g_schedule", "title", "start_time", "end_time", "time_zone", "organizer_email", "organizer_name", "description")
    VALUES (1, 1, 'Standup', '2026-10-01 09:00:00', '2026-10-01 10:00:00', 'UTC', 'a@example.com', 'A', '');
INSERT INTO "g_attendee" ("g_meeting_id", "email") VALUES (1, 'b@example.com');
INSERT INTO "g_document" ("g_meeting_id", "file_name", "mime_type", "file_size", "hash_md5") VALUES (1, 'a.pdf', 'application/pdf', 1, 'x');
INSERT INTO "meeting" ("customer_id", "g_meeting_id", "mailbox_id", "will_attend") VALUES (1, 1, 1, 'yes');
INSERT INTO "reminder_event" ("customer_id", "mailbox_id", "g_meeting_id", "scheduled_at") VALUES (1, 1, 1, '2026-10-01 08:45:00');
`)
	if db.Engine == store.Postgres {
		// Explicit ids leave the sequences behind; a real database would not be.
		exec(t, db, `SELECT setval('g_chat_message_id_seq', 9); SELECT setval('g_chat_id_seq', 2);`)
	}
}

// describe lists a database's schema, one line per column, index, foreign
// key and trigger, in an order and spelling that do not depend on how the
// schema got there: column order and whitespace are left out.
func describe(t *testing.T, db *store.DB) []string {
	t.Helper()
	if db.Engine == store.Postgres {
		return describePostgres(t, db)
	}
	return describeSQLite(t, db)
}

func describeSQLite(t *testing.T, db *store.DB) []string {
	var out []string
	tables := rows(t, db, `SELECT "name" FROM "sqlite_master" WHERE "type" = 'table' AND "name" NOT LIKE 'sqlite_%' ORDER BY "name"`)
	for _, table := range tables {
		for _, row := range rows(t, db, fmt.Sprintf(`SELECT "name", "type", "notnull", COALESCE("dflt_value", ''), "pk" FROM pragma_table_info('%s')`, table)) {
			out = append(out, "column "+table+" "+row)
		}
		for _, row := range rows(t, db, fmt.Sprintf(`SELECT "table", "from", "to", "on_update", "on_delete" FROM pragma_foreign_key_list('%s')`, table)) {
			out = append(out, "fk "+table+" "+row)
		}
		for _, index := range rows(t, db, fmt.Sprintf(`SELECT "name", "unique", "origin" FROM pragma_index_list('%s')`, table)) {
			name := strings.Fields(index)[0]
			cols := strings.Join(rows(t, db, fmt.Sprintf(`SELECT "name" FROM pragma_index_info('%s') ORDER BY "seqno"`, name)), ",")
			// SQLite numbers the indexes behind UNIQUE columns by table.
			if strings.HasPrefix(name, "sqlite_autoindex_") {
				index = "auto" + index[len(name):]
			}
			out = append(out, "index "+table+" "+index+" ("+cols+")")
		}
	}
	space := regexp.MustCompile(`\s+`)
	for _, sql := range rows(t, db, `SELECT "sql" FROM "sqlite_master" WHERE "type" IN ('trigger', 'view') ORDER BY "name"`) {
		out = append(out, "sql "+space.ReplaceAllString(sql, " "))
	}
	slices.Sort(out)
	return out
}

func describePostgres(t *testing.T, db *store.DB) []string {
	var out []string
	out = append(out, prefixed("column ", rows(t, db,
		`SELECT "table_name", "column_name", "data_type", COALESCE("udt_name", ''), COALESCE("character_maximum_length", 0), "is_nullable", COALESCE("column_default", ''), COALESCE("generation_expression", '') `+
			`FROM "information_schema"."columns" WHERE "table_schema" = current_schema()`))...)
	out = append(out, prefixed("index ", rows(t, db,
		`SELECT "tablename", "indexname", replace("indexdef", current_schema() || '.', '') FROM "pg_indexes" WHERE "schemaname" = current_schema()`))...)
	out = append(out, prefixed("constraint ", rows(t, db,
		`SELECT "conrelid"::regclass::text, "conname", pg_get_constraintdef("oid") FROM "pg_constraint" `+
			`WHERE "connamespace" = current_schema()::regnamespace`))...)
	out = append(out, prefixed("type ", rows(t, db,
		`SELECT "t"."typname", string_agg("e"."enumlabel", ',' ORDER BY "e"."enumsortorder") FROM "pg_type" "t" `+
			`JOIN "pg_enum" "e" ON "e"."enumtypid" = "t"."oid" WHERE "t"."typnamespace" = current_schema()::regnamespace GROUP BY "t"."typname"`))...)
	slices.Sort(out)
	return out
}

func diff(got, want []string) []string {
	var out []string
	for _, line := range got {
		if !slices.Contains(want, line) {
			out = append(out, "migrated database has, new one has not: "+line)
		}
	}
	for _, line := range want {
		if !slices.Contains(got, line) {
			out = append(out, "new database has, migrated one has not: "+line)
		}
	}
	return out
}

func prefixed(prefix string, lines []string) []string {
	for i := range lines {
		lines[i] = prefix + lines[i]
	}
	return lines
}

// rows returns each row of a query as its columns joined by spaces.
func rows(t *testing.T, db *store.DB, query string) []string {
	t.Helper()
	rs, err := db.QueryContext(context.Background(), query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rs.Close()
	cols, err := rs.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rs.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rs.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(vals))
		for i, v := range vals {
			parts[i] = v.String
		}
		out = append(out, strings.Join(parts, " "))
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func count(t *testing.T, db *store.DB, table string) int {
	t.Helper()
	n, err := store.SelectInt(context.Background(), db, `SELECT COUNT(*) FROM "`+table+`"`)
	if err != nil {
		t.Fatal(err)
	}
	return int(n)
}

func searchChat(t *testing.T, db *store.DB, word string) int {
	t.Helper()
	query := `SELECT COUNT(*) FROM "g_chat_message_fts" WHERE "g_chat_message_fts" MATCH ?`
	if db.Engine == store.Postgres {
		query = `SELECT COUNT(*) FROM "g_chat_message" WHERE "search" @@ to_tsquery('simple', ?)`
	}
	n, err := store.SelectInt(context.Background(), db, query, word)
	if err != nil {
		t.Fatal(err)
	}
	return int(n)
}

// run executes a script file on one connection, as psql or sqlite3 would.
func run(t *testing.T, db *store.DB, path string) {
	t.Helper()
	script, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, db, string(script))
}

func exec(t *testing.T, db *store.DB, script string) {
	t.Helper()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, script); err != nil {
		t.Fatalf("run script: %v", err)
	}
}

func engineName(db *store.DB) string {
	if db.Engine == store.Postgres {
		return "postgresql"
	}
	return "sqlite"
}

func searchDDL(db *store.DB) string {
	if db.Engine == store.Postgres {
		return schema.SearchPostgreSQL
	}
	return schema.SearchSQLite
}
