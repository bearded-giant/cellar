package drivers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// These run against a real server and are skipped unless CELLAR_PG_URL is set:
//
//	CELLAR_PG_URL='postgres://user:pass@127.0.0.1:5432/postgres?sslmode=require' go test ./drivers -run Integration
//
// The role needs CREATEDB and pg_signal_backend (or superuser). Use a direct
// connection: behind a transaction pooler the session is not pinned to a backend
// and SessionReopensAfterDrop terminates the connection it runs on.
func pgIntegration(t *testing.T) *Postgres {
	t.Helper()
	url := os.Getenv("CELLAR_PG_URL")
	if url == "" {
		t.Skip("CELLAR_PG_URL not set")
	}
	pg := &Postgres{}
	if err := pg.Connect(url); err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = pg.Close() })
	return pg
}

func mustExec(t *testing.T, pg *Postgres, query string) {
	t.Helper()
	if _, err := pg.ExecuteDMLStatement(context.Background(), query); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func sessionPID(t *testing.T, pg *Postgres) string {
	t.Helper()
	rows, _, err := pg.ExecuteQuery(context.Background(), "SELECT pg_backend_pid()", 0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("pg_backend_pid: rows=%v err=%v", rows, err)
	}
	return rows[1][0]
}

func TestPostgresIntegration_CrossDatabaseUsesConnectConfig(t *testing.T) {
	pg := pgIntegration(t)
	other := fmt.Sprintf("cellar_it_%d", os.Getpid())
	mustExec(t, pg, "CREATE DATABASE "+other)
	t.Cleanup(func() { mustExec(t, pg, "DROP DATABASE "+other+" WITH (FORCE)") })

	// on a TLS-only server this fails unless sslmode travels with the config
	if _, err := pg.GetTables(other); err != nil {
		t.Fatalf("GetTables on another database: %v", err)
	}
	if _, err := pg.GetViews(other); err != nil {
		t.Fatalf("GetViews on another database: %v", err)
	}
	if len(pg.pools) != 1 {
		t.Errorf("the second call must reuse the pool, have %d pools", len(pg.pools))
	}
}

func TestPostgresIntegration_FailedTransactionStaysInSession(t *testing.T) {
	pg := pgIntegration(t)
	ctx := context.Background()

	mustExec(t, pg, "BEGIN")
	if got := pg.TxStatus(); got != "open" {
		t.Errorf("TxStatus after BEGIN = %q, want open", got)
	}
	if _, _, err := pg.ExecuteQuery(ctx, "SELECT 1/0", 0); err == nil {
		t.Fatal("division by zero must fail")
	}
	if got := pg.TxStatus(); got != "failed" {
		t.Errorf("TxStatus after a failed statement = %q, want failed", got)
	}

	// metadata runs on the pool and must not see the editor's aborted transaction
	if _, err := pg.GetTables(pg.CurrentDatabase); err != nil {
		t.Errorf("GetTables while the editor transaction is aborted: %v", err)
	}
	if _, err := pg.GetDatabases(); err != nil {
		t.Errorf("GetDatabases while the editor transaction is aborted: %v", err)
	}

	mustExec(t, pg, "ROLLBACK")
	if got := pg.TxStatus(); got != "" {
		t.Errorf("TxStatus after ROLLBACK = %q, want idle", got)
	}
}

func TestPostgresIntegration_SessionKeepsState(t *testing.T) {
	pg := pgIntegration(t)
	ctx := context.Background()

	mustExec(t, pg, "CREATE TEMP TABLE cellar_it_tmp (x int)")
	mustExec(t, pg, "INSERT INTO cellar_it_tmp VALUES (7)")
	mustExec(t, pg, "SET application_name = 'cellar-it'")

	rows, _, err := pg.ExecuteQuery(ctx, "SELECT x, current_setting('application_name') FROM cellar_it_tmp", 0)
	if err != nil {
		t.Fatalf("temp table must still exist on the next run: %v", err)
	}
	if len(rows) != 2 || rows[1][0] != "7" || rows[1][1] != "cellar-it" {
		t.Errorf("rows = %v", rows)
	}
}

func TestPostgresIntegration_CancelKeepsSession(t *testing.T) {
	pg := pgIntegration(t)
	before := sessionPID(t, pg)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := pg.ExecuteQuery(ctx, "SELECT pg_sleep(30)", 0)
	if err == nil {
		t.Fatal("a canceled query must return an error")
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Errorf("cancel took %v, the server kept running the query", elapsed)
	}

	if after := sessionPID(t, pg); after != before {
		t.Errorf("cancel must keep the editor connection, backend pid %s -> %s", before, after)
	}
}

func TestPostgresIntegration_SessionReopensAfterDrop(t *testing.T) {
	pg := pgIntegration(t)
	ctx := context.Background()
	before := sessionPID(t, pg)

	if _, err := pg.Connection.ExecContext(ctx, "SELECT pg_terminate_backend($1::int)", before); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	pg.sessionUsed = time.Time{} // as if the editor had sat idle

	rows, _, err := pg.ExecuteQuery(ctx, "SELECT 1", 0)
	if err != nil {
		t.Fatalf("an idle session that dropped must reopen transparently: %v", err)
	}
	if len(rows) != 2 || rows[1][0] != "1" {
		t.Errorf("rows = %v", rows)
	}
	if after := sessionPID(t, pg); after == before {
		t.Error("expected a new backend after the drop")
	}
}

func TestPostgresIntegration_DroppedTransactionIsReported(t *testing.T) {
	pg := pgIntegration(t)
	ctx := context.Background()

	mustExec(t, pg, "CREATE TEMP TABLE cellar_it_txn (x int)")
	mustExec(t, pg, "BEGIN")
	pid := sessionPID(t, pg)
	if _, err := pg.Connection.ExecContext(ctx, "SELECT pg_terminate_backend($1::int)", pid); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	pg.sessionUsed = time.Time{}

	// running this outside the lost transaction would autocommit it
	_, err := pg.ExecuteDMLStatement(ctx, "DELETE FROM pg_class WHERE false")
	if !errors.Is(err, ErrTransactionLost) {
		t.Fatalf("err = %v, want ErrTransactionLost", err)
	}
	if got := pg.TxStatus(); got != "" {
		t.Errorf("TxStatus after the loss = %q, want idle", got)
	}
	if _, _, err := pg.ExecuteQuery(ctx, "SELECT 1", 0); err != nil {
		t.Errorf("the next statement must run on a fresh session: %v", err)
	}
}

func TestPostgresIntegration_ApplicationName(t *testing.T) {
	pg := pgIntegration(t)
	var name string
	if err := pg.Connection.QueryRow("SELECT current_setting('application_name')").Scan(&name); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(name, "cellar") && os.Getenv("PGAPPNAME") == "" {
		t.Errorf("application_name = %q, want cellar", name)
	}
}

func pgFixtureSchema(t *testing.T, pg *Postgres) {
	t.Helper()
	mustExec(t, pg, "DROP SCHEMA IF EXISTS cellar_it CASCADE")
	t.Cleanup(func() { mustExec(t, pg, "DROP SCHEMA IF EXISTS cellar_it CASCADE") })
	for _, stmt := range []string{
		`CREATE SCHEMA cellar_it`,
		`CREATE TYPE cellar_it.mood AS ENUM ('a', 'b')`,
		`CREATE TABLE cellar_it.cpk (a int, b int, c text, PRIMARY KEY (b, a), CONSTRAINT c_chk CHECK (c <> ''))`,
		`CREATE TABLE cellar_it.child (id int PRIMARY KEY, pb int, pa int, CONSTRAINT child_fk FOREIGN KEY (pb, pa) REFERENCES cellar_it.cpk (b, a))`,
		`CREATE TABLE cellar_it.part (id int, ts date) PARTITION BY RANGE (ts)`,
		`CREATE INDEX part_id_idx ON cellar_it.part (id)`,
		`CREATE TABLE cellar_it.plain (id int PRIMARY KEY, lower_name text)`,
		`CREATE UNIQUE INDEX plain_expr_idx ON cellar_it.plain (lower(lower_name), id)`,
		`CREATE TABLE cellar_it."MixedCase" ("userId" int PRIMARY KEY, "order" cellar_it.mood, tags text[])`,
		`CREATE TABLE cellar_it."a.b" (id int)`,
		`INSERT INTO cellar_it."a.b" VALUES (1)`,
		`CREATE TABLE cellar_it."we""ird" (id int)`,
		`INSERT INTO cellar_it."we""ird" VALUES (2)`,
	} {
		mustExec(t, pg, stmt)
	}
}

func rowsWhere(rows [][]string, col int, want string) [][]string {
	var out [][]string
	for _, r := range rows[1:] {
		if r[col] == want {
			out = append(out, r)
		}
	}
	return out
}

func TestPostgresIntegration_Metadata(t *testing.T) {
	pg := pgIntegration(t)
	pgFixtureSchema(t, pg)
	db := pg.CurrentDatabase

	t.Run("constraints list each key column once and include checks", func(t *testing.T) {
		rows, err := pg.GetConstraints(db, "cellar_it.cpk")
		if err != nil {
			t.Fatal(err)
		}
		pk := rowsWhere(rows, 2, "PRIMARY KEY")
		if len(pk) != 2 || pk[0][1] != "b" || pk[1][1] != "a" {
			t.Errorf("primary key rows = %v, want b then a", pk)
		}
		chk := rowsWhere(rows, 2, "CHECK")
		if len(chk) != 1 || chk[0][0] != "c_chk" || !strings.Contains(chk[0][3], "<>") {
			t.Errorf("check rows = %v", chk)
		}
	})

	t.Run("primary key columns come back in key order", func(t *testing.T) {
		cols, err := pg.GetPrimaryKeyColumnNames(db, "cellar_it.cpk")
		if err != nil || len(cols) != 2 || cols[0] != "b" || cols[1] != "a" {
			t.Errorf("cols = %v err = %v, want [b a]", cols, err)
		}
	})

	t.Run("foreign keys pair columns in order", func(t *testing.T) {
		rows, err := pg.GetForeignKeys(db, "cellar_it.child")
		if err != nil {
			t.Fatal(err)
		}
		want := [][]string{
			{"child_fk", "pb", "cellar_it", "cpk", "b"},
			{"child_fk", "pa", "cellar_it", "cpk", "a"},
		}
		if fmt.Sprint(rows[1:]) != fmt.Sprint(want) {
			t.Errorf("fks = %v, want %v", rows[1:], want)
		}
	})

	t.Run("indexes cover partitioned tables and expressions", func(t *testing.T) {
		rows, err := pg.GetIndexes(db, "cellar_it.part")
		if err != nil || len(rowsWhere(rows, 0, "part_id_idx")) != 1 {
			t.Errorf("partitioned table indexes = %v err = %v", rows, err)
		}
		rows, err = pg.GetIndexes(db, "cellar_it.plain")
		if err != nil {
			t.Fatal(err)
		}
		expr := rowsWhere(rows, 0, "plain_expr_idx")
		if len(expr) != 2 || expr[0][1] != "lower(lower_name)" || expr[1][1] != "id" || expr[0][3] != "YES" {
			t.Errorf("expression index rows = %v", expr)
		}
	})

	t.Run("columns report real type names", func(t *testing.T) {
		rows, err := pg.GetTableColumns(db, "cellar_it.MixedCase")
		if err != nil || len(rows) != 4 {
			t.Fatalf("rows = %v err = %v", rows, err)
		}
		if rows[1][0] != "userId" || rows[1][1] != "integer" || rows[1][2] != "NO" {
			t.Errorf("userId row = %v", rows[1])
		}
		if !strings.HasSuffix(rows[2][1], "mood") || rows[3][1] != "text[]" {
			t.Errorf("types = %q, %q; want the enum name and text[]", rows[2][1], rows[3][1])
		}
	})

	t.Run("names with dots and quotes resolve", func(t *testing.T) {
		for ref, want := range map[string]string{`cellar_it.a.b`: "1", `cellar_it.we"ird`: "2"} {
			rows, _, _, err := pg.GetRecords(context.Background(), db, ref, "", "", 0, 10)
			if err != nil || len(rows) != 2 || rows[1][0] != want {
				t.Errorf("GetRecords(%q) rows = %v err = %v", ref, rows, err)
			}
			if _, err := pg.GetTableColumns(db, ref); err != nil {
				t.Errorf("GetTableColumns(%q): %v", ref, err)
			}
			if _, err := pg.GetTableDDL(db, ref); err != nil {
				t.Errorf("GetTableDDL(%q): %v", ref, err)
			}
		}
	})
}

func TestPostgresIntegration_UnsortedBrowseFollowsPrimaryKey(t *testing.T) {
	pg := pgIntegration(t)
	pgFixtureSchema(t, pg)
	// inserted out of key order, then updated so heap order differs from key order
	mustExec(t, pg, "INSERT INTO cellar_it.cpk (a, b, c) VALUES (3, 1, 'x'), (1, 1, 'y'), (2, 1, 'z')")
	mustExec(t, pg, "UPDATE cellar_it.cpk SET c = 'yy' WHERE a = 1")

	var got []string
	for offset := 0; offset < 3; offset++ {
		rows, total, _, err := pg.GetRecords(context.Background(), pg.CurrentDatabase, "cellar_it.cpk", "", "", offset, 1)
		if err != nil || total != 3 || len(rows) != 2 {
			t.Fatalf("page %d: rows = %v total = %d err = %v", offset, rows, total, err)
		}
		got = append(got, rows[1][0])
	}
	if strings.Join(got, ",") != "1,2,3" {
		t.Errorf("single-row pages returned a = %v, want 1,2,3 with no repeats", got)
	}
}

func TestPostgresIntegration_ResultRendering(t *testing.T) {
	pg := pgIntegration(t)
	rows, _, err := pg.ExecuteQuery(context.Background(), `SELECT NULL::text AS n, ''::text AS e, '\x00ff1b5b'::bytea AS b, ''::bytea AS eb`, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"NULL&", "EMPTY&", `\x00ff1b5b`, "EMPTY&"}
	if len(rows) != 2 || fmt.Sprint(rows[1]) != fmt.Sprint(want) {
		t.Errorf("editor row = %q, want %q", rows[1], want)
	}

	pgFixtureSchema(t, pg)
	mustExec(t, pg, `CREATE TABLE cellar_it.bin (id int PRIMARY KEY, b bytea)`)
	mustExec(t, pg, `INSERT INTO cellar_it.bin VALUES (1, '\x1b5b324a')`)
	recs, _, _, err := pg.GetRecords(context.Background(), pg.CurrentDatabase, "cellar_it.bin", "", "", 0, 10)
	if err != nil || len(recs) != 2 || recs[1][1] != `\x1b5b324a` {
		t.Errorf("browse rows = %q err = %v, want hex for bytea", recs, err)
	}
}

func TestPostgresIntegration_ReadOnlyIsEnforcedByServer(t *testing.T) {
	url := os.Getenv("CELLAR_PG_URL")
	if url == "" {
		t.Skip("CELLAR_PG_URL not set")
	}
	pg := &Postgres{}
	pg.SetReadOnly(true)
	if err := pg.Connect(url); err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = pg.Close() })
	ctx := context.Background()

	// statements the keyword check cannot see through still fail on the server
	for _, stmt := range []string{
		"CREATE TABLE cellar_it_ro (x int)",
		"SELECT nextval(pg_catalog.format('%I', 'no_such_seq')::regclass)",
	} {
		if _, err := pg.ExecuteDMLStatement(ctx, stmt); err == nil {
			t.Errorf("%q succeeded on a read-only connection", stmt)
		}
	}
	_, err := pg.ExecuteDMLStatement(ctx, "CREATE TABLE cellar_it_ro (x int)")
	if err == nil || !strings.Contains(err.Error(), "read-only transaction") {
		t.Errorf("err = %v, want the server's read-only transaction error", err)
	}

	// pooled connections (browse, metadata) carry the same default
	var setting string
	if err := pg.Connection.QueryRowContext(ctx, "SHOW default_transaction_read_only").Scan(&setting); err != nil || setting != "on" {
		t.Errorf("pool default_transaction_read_only = %q err = %v, want on", setting, err)
	}
	if _, _, err := pg.ExecuteQuery(ctx, "SELECT 1", 0); err != nil {
		t.Errorf("reads must still work: %v", err)
	}
}

func TestPostgresIntegration_StatementTimeoutBoundsTheEditorSessionOnly(t *testing.T) {
	url := os.Getenv("CELLAR_PG_URL")
	if url == "" {
		t.Skip("CELLAR_PG_URL not set")
	}
	pg := &Postgres{}
	pg.SetStatementTimeout(300 * time.Millisecond)
	if err := pg.Connect(url); err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = pg.Close() })
	ctx := context.Background()

	start := time.Now()
	_, _, err := pg.ExecuteQuery(ctx, "SELECT pg_sleep(10)", 0)
	if err == nil || !strings.Contains(err.Error(), "statement timeout") {
		t.Fatalf("err = %v, want the server's statement timeout", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("the statement ran %v under a 300ms timeout", elapsed)
	}

	// the session outlives the timeout and keeps the setting
	rows, _, err := pg.ExecuteQuery(ctx, "SHOW statement_timeout", 0)
	if err != nil || len(rows) != 2 || rows[1][0] != "300ms" {
		t.Errorf("session statement_timeout: rows = %v err = %v, want 300ms", rows, err)
	}

	// browse and metadata run on the pool and are not bounded
	var setting string
	if err := pg.Connection.QueryRowContext(ctx, "SHOW statement_timeout").Scan(&setting); err != nil || setting != "0" {
		t.Errorf("pool statement_timeout = %q err = %v, want 0", setting, err)
	}

	// a transaction that timed out is failed: COMMIT rolls it back, as the status line says
	mustExec(t, pg, "BEGIN")
	if _, _, err := pg.ExecuteQuery(ctx, "SELECT pg_sleep(10)", 0); err == nil {
		t.Fatal("the statement must time out inside the transaction too")
	}
	if got := pg.TxStatus(); got != "failed" {
		t.Errorf("TxStatus after a timeout in a transaction = %q, want failed", got)
	}
	mustExec(t, pg, "COMMIT")
	if got := pg.TxStatus(); got != "" {
		t.Errorf("TxStatus after COMMIT = %q, want idle", got)
	}
}

func explainFixtureCount(t *testing.T, pg *Postgres) string {
	t.Helper()
	rows, _, err := pg.ExecuteQuery(context.Background(), "SELECT count(*) FROM cellar_it_explain", 0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("count: rows=%v err=%v", rows, err)
	}
	return rows[1][0]
}

func TestPostgresIntegration_ExplainKeepsNothingItRan(t *testing.T) {
	pg := pgIntegration(t)
	ctx := context.Background()
	mustExec(t, pg, "CREATE TEMP TABLE cellar_it_explain AS SELECT generate_series(1, 3) AS x")

	plan, err := pg.Explain(ctx, "DELETE FROM cellar_it_explain", true)
	if err != nil {
		t.Fatalf("explain analyze: %v", err)
	}
	if joined := strings.Join(plan, "\n"); !strings.Contains(joined, "Delete on") || !strings.Contains(joined, "actual") {
		t.Errorf("plan = %q, want an analyzed Delete node", joined)
	}
	if got := explainFixtureCount(t, pg); got != "3" || pg.TxStatus() != "" {
		t.Errorf("after explain analyze: %s rows, TxStatus %q; the delete must be rolled back and the session idle", got, pg.TxStatus())
	}

	plan, err = pg.Explain(ctx, "DELETE FROM cellar_it_explain", false)
	if err != nil || len(plan) == 0 || strings.Contains(strings.Join(plan, "\n"), "actual") {
		t.Errorf("plain explain must plan without running: plan=%q err=%v", plan, err)
	}

	// inside the user's own transaction: their work stays, only the explained statement is undone
	mustExec(t, pg, "BEGIN")
	mustExec(t, pg, "INSERT INTO cellar_it_explain VALUES (4)")
	if _, err := pg.Explain(ctx, "DELETE FROM cellar_it_explain", true); err != nil {
		t.Fatalf("explain analyze in a transaction: %v", err)
	}
	if got := explainFixtureCount(t, pg); got != "4" || pg.TxStatus() != "open" {
		t.Errorf("in a transaction: %s rows, TxStatus %q; want 4 rows and the transaction still open", got, pg.TxStatus())
	}
	if _, err := pg.Explain(ctx, "SELECT 1/0", true); err == nil {
		t.Error("a failing statement must return its error")
	}
	if got := pg.TxStatus(); got != "open" {
		t.Errorf("TxStatus after a failed explain = %q: it must not fail the user's transaction", got)
	}
	mustExec(t, pg, "ROLLBACK")
	if got := explainFixtureCount(t, pg); got != "3" {
		t.Errorf("after the user's ROLLBACK: %s rows, want 3", got)
	}
}

func TestPostgresIntegration_ExplainCancelLeavesNoTransaction(t *testing.T) {
	pg := pgIntegration(t)
	before := sessionPID(t, pg)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := pg.Explain(ctx, "SELECT pg_sleep(30)", true); err == nil {
		t.Fatal("a canceled explain must return an error")
	}
	if got := pg.TxStatus(); got != "" {
		t.Errorf("TxStatus after a canceled explain = %q, want idle", got)
	}
	if after := sessionPID(t, pg); after != before {
		t.Errorf("cancel must keep the editor connection, backend pid %s -> %s", before, after)
	}
}

// every value is checked against the server's own ::text of it, so the expected side is never typed by hand
func TestPostgresIntegration_TypedCellsReadAsPostgresText(t *testing.T) {
	pg := pgIntegration(t)
	ctx := context.Background()
	// an offset with minutes, and one with seconds before 1906
	mustExec(t, pg, "SET TIME ZONE 'Asia/Kolkata'")

	values := []string{
		"DATE '2026-01-02'",
		"DATE '0044-03-15 BC'",
		"'infinity'::date",
		"TIMESTAMP '2026-01-02 03:04:05'",
		"TIMESTAMP '2026-01-02 03:04:05.5'",
		"TIMESTAMP '2026-01-02 03:04:05.123456'",
		"TIMESTAMP '0044-03-15 12:00:00 BC'",
		"'-infinity'::timestamp",
		"TIMESTAMPTZ '2026-01-02 03:04:05.25+00'",
		"TIMESTAMPTZ '1900-01-01 00:00:00+00'",
		"TIMESTAMPTZ '2026-06-01 00:00:00-04'",
		"'infinity'::timestamptz",
		"0.1::float4",
		"1e5::float4",
		"1e6::float4",
		"16777216::float4",
		"1.5e-5::float4",
		"1000000::float8",
		"1e14::float8",
		"1e15::float8",
		"123456789.125::float8",
		"1e-4::float8",
		"1e-5::float8",
		"'NaN'::float8",
		"'Infinity'::float8",
		"'-Infinity'::float8",
		"'-0'::float8",
		"TIMESTAMP '20000-01-01 00:00:00'",
		"NULL::timestamptz",
		"NULL::float8",
	}
	for _, v := range values {
		rows, _, err := pg.ExecuteQuery(ctx, fmt.Sprintf("SELECT %s AS v, coalesce((%s)::text, 'NULL&') AS want", v, v), 0)
		if err != nil || len(rows) != 2 {
			t.Errorf("%s: rows=%v err=%v", v, rows, err)
			continue
		}
		if rows[1][0] != rows[1][1] {
			t.Errorf("%s reads %q, postgres writes %q", v, rows[1][0], rows[1][1])
		}
	}

	bools, _, err := pg.ExecuteQuery(ctx, "SELECT true, false, NULL::bool", 0)
	if err != nil || len(bools) != 2 || fmt.Sprint(bools[1]) != "[true false NULL&]" {
		t.Errorf("bool row = %q err = %v, want true, false, NULL&", bools, err)
	}

	pgFixtureSchema(t, pg)
	mustExec(t, pg, `CREATE VIEW cellar_it.typed AS SELECT d, d::text AS d_text, ts, ts::text AS ts_text, f, f::text AS f_text
		FROM (SELECT DATE '2026-01-02' AS d, TIMESTAMP '2026-01-02 03:04:05.5' AS ts, 1000000::float8 AS f) v`)
	recs, _, _, err := pg.GetRecords(ctx, pg.CurrentDatabase, "cellar_it.typed", "", "", 0, 10)
	if err != nil || len(recs) != 2 {
		t.Fatalf("browse rows = %q err = %v", recs, err)
	}
	for i := 0; i < len(recs[1]); i += 2 {
		if recs[1][i] != recs[1][i+1] {
			t.Errorf("browse column %s reads %q, postgres writes %q", recs[0][i], recs[1][i], recs[1][i+1])
		}
	}
}

func TestPostgresIntegration_NoticesFollowTheEditorStatement(t *testing.T) {
	pg := pgIntegration(t)
	ctx := context.Background()

	mustExec(t, pg, "DO $$ BEGIN RAISE NOTICE 'one'; RAISE WARNING 'two' USING DETAIL = 'because', HINT = 'try three'; END $$")
	want := []string{"NOTICE: one", "WARNING: two\nDETAIL: because\nHINT: try three"}
	if got := pg.Notices(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("notices = %q, want %q", got, want)
	}

	if _, _, err := pg.ExecuteQuery(ctx, "SELECT 1", 0); err != nil {
		t.Fatal(err)
	}
	if got := pg.Notices(); len(got) != 0 {
		t.Errorf("a statement that raised nothing still shows %q", got)
	}

	pgFixtureSchema(t, pg)
	mustExec(t, pg, `CREATE FUNCTION cellar_it.noisy() RETURNS int LANGUAGE plpgsql AS $$ BEGIN RAISE NOTICE 'noisy'; RETURN 1; END $$`)
	mustExec(t, pg, `CREATE VIEW cellar_it.noisy_view AS SELECT cellar_it.noisy() AS n`)
	if got := pg.Notices(); len(got) != 0 {
		t.Fatalf("setup raised %q", got)
	}
	// browse runs on the pool: its notices are not the editor's
	if _, _, _, err := pg.GetRecords(ctx, pg.CurrentDatabase, "cellar_it.noisy_view", "", "", 0, 10); err != nil {
		t.Fatal(err)
	}
	if got := pg.Notices(); len(got) != 0 {
		t.Errorf("a browse load put %q among the editor's notices", got)
	}
	if _, _, err := pg.ExecuteQuery(ctx, "SELECT cellar_it.noisy()", 0); err != nil {
		t.Fatal(err)
	}
	if got := pg.Notices(); len(got) != 1 || got[0] != "NOTICE: noisy" {
		t.Errorf("notices of a select = %q", got)
	}
	if _, err := pg.Explain(ctx, "SELECT cellar_it.noisy()", true); err != nil {
		t.Fatal(err)
	}
	if got := pg.Notices(); len(got) != 1 || got[0] != "NOTICE: noisy" {
		t.Errorf("notices of an analyzed statement = %q", got)
	}

	mustExec(t, pg, fmt.Sprintf("DO $$ BEGIN FOR i IN 1..%d LOOP RAISE NOTICE 'n %%', i; END LOOP; END $$", pgMaxNotices+50))
	got := pg.Notices()
	if len(got) != pgMaxNotices+1 || got[0] != "NOTICE: n 1" || !strings.Contains(got[pgMaxNotices], "not kept") {
		t.Errorf("a noisy loop kept %d notices, last %q; want the first %d and a marker", len(got), got[len(got)-1], pgMaxNotices)
	}
}

func TestPostgresIntegration_RoutinesListAndDefine(t *testing.T) {
	pg := pgIntegration(t)
	pgFixtureSchema(t, pg)
	for _, stmt := range []string{
		`CREATE FUNCTION cellar_it.add(a int, b int) RETURNS int LANGUAGE sql AS 'SELECT a + b'`,
		`CREATE FUNCTION cellar_it.add(a text, b text) RETURNS text LANGUAGE sql AS 'SELECT a || b'`,
		`CREATE FUNCTION cellar_it."Mixed.Name"(m cellar_it.mood) RETURNS int LANGUAGE sql AS 'SELECT 1'`,
		`CREATE PROCEDURE cellar_it.touch(x int) LANGUAGE plpgsql AS $$ BEGIN NULL; END $$`,
		`CREATE AGGREGATE cellar_it.total(int) (SFUNC = int4pl, STYPE = int)`,
	} {
		mustExec(t, pg, stmt)
	}
	db := pg.CurrentDatabase

	funcs, err := pg.GetFunctions(db)
	if err != nil {
		t.Fatal(err)
	}
	wantFuncs := []string{"Mixed.Name(cellar_it.mood)", "add(integer, integer)", "add(text, text)"}
	if fmt.Sprint(funcs["cellar_it"]) != fmt.Sprint(wantFuncs) {
		t.Errorf("functions = %q, want %q (overloads apart, no aggregate)", funcs["cellar_it"], wantFuncs)
	}
	if len(funcs["pg_catalog"]) != 0 || len(funcs["information_schema"]) != 0 {
		t.Error("system schemas must stay out of the function list")
	}
	procs, err := pg.GetProcedures(db)
	if err != nil || fmt.Sprint(procs["cellar_it"]) != "[touch(integer)]" {
		t.Errorf("procedures = %q err = %v", procs["cellar_it"], err)
	}

	for ref, want := range map[string]string{
		"cellar_it.add(text, text)":            "FUNCTION cellar_it.add(a text, b text)",
		"cellar_it.add(integer, integer)":      "FUNCTION cellar_it.add(a integer, b integer)",
		"cellar_it.Mixed.Name(cellar_it.mood)": `FUNCTION cellar_it."Mixed.Name"(m cellar_it.mood)`,
	} {
		def, err := pg.GetFunctionDefinition(db, ref)
		if err != nil || !strings.Contains(def, want) {
			t.Errorf("definition of %s = %q err = %v, want it to hold %q", ref, def, err, want)
		}
	}
	if def, err := pg.GetProcedureDefinition(db, "cellar_it.touch(integer)"); err != nil || !strings.Contains(def, "PROCEDURE cellar_it.touch(IN x integer)") {
		t.Errorf("procedure definition = %q err = %v", def, err)
	}
	if _, err := pg.GetFunctionDefinition(db, "cellar_it.nope()"); err == nil {
		t.Error("a missing function must be an error")
	}
	if _, err := pg.GetFunctionDefinition(db, "cellar_it.total(integer)"); err == nil {
		t.Error("an aggregate has no definition to show: want an error, not a server failure passed off as source")
	}

	// an extension's functions are not the user's: contrib is not on every server, so only checked where it installs
	if _, err := pg.ExecuteDMLStatement(context.Background(), "CREATE EXTENSION pgcrypto SCHEMA cellar_it"); err != nil {
		t.Logf("pgcrypto not installable here, extension filter not checked: %v", err)
		return
	}
	funcs, err = pg.GetFunctions(db)
	if err != nil || fmt.Sprint(funcs["cellar_it"]) != fmt.Sprint(wantFuncs) {
		t.Errorf("with an extension in the schema, functions = %q err = %v, want only %q", funcs["cellar_it"], err, wantFuncs)
	}
}
