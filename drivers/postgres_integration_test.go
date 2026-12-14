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
// The role needs CREATEDB and pg_signal_backend (or superuser).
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
		t.Fatal("a cancelled query must return an error")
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
