// Package migrations holds the SQL that brings an existing database up to
// schema/webmail.dbml. A new database never needs it: the server creates the
// current schema in an empty one (ADR 19).
//
// Each migration is a numbered pair of scripts, one per engine, drafted with
// `dbml-tools migrate` from the DBML before and after the change and then
// reviewed and edited by hand (ADR 12). An operator runs them in order, with
// psql or sqlite3, while the server and the worker are stopped; the header of
// each script says what it changes and which data it drops. The server never
// runs them itself and keeps no record of which have run.
//
// testdata holds the schema each migration starts from, and the test here
// builds that schema, fills it, migrates it, and checks that the result is the
// schema a new database gets, on SQLite and, with WEBMAIL_TEST_POSTGRES_DSN
// set, on PostgreSQL.
package migrations
