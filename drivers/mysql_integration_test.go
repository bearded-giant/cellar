package drivers

import (
	"context"
	"os"
	"strings"
	"testing"
)

// These run against a real server and are skipped unless CELLAR_MYSQL_URL is set
// (scripts/test-mysql.sh starts one in Docker):
//
//	CELLAR_MYSQL_URL='mysql://root:secret@127.0.0.1:3306/' go test ./drivers -run MySQLIntegration
//
// The user must be able to create a database and a function.
func mysqlIntegration(t *testing.T, readOnly bool) *MySQL {
	t.Helper()
	url := os.Getenv("CELLAR_MYSQL_URL")
	if url == "" {
		t.Skip("CELLAR_MYSQL_URL not set")
	}
	my := &MySQL{}
	my.SetReadOnly(readOnly)
	if err := my.Connect(url); err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = my.Close() })
	return my
}

func TestMySQLIntegration_ReadOnlyIsEnforcedByServer(t *testing.T) {
	ctx := context.Background()
	rw := mysqlIntegration(t, false)
	exec := func(query string) {
		t.Helper()
		if _, err := rw.ExecuteDMLStatement(ctx, query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec("DROP DATABASE IF EXISTS cellar_it")
	t.Cleanup(func() { _, _ = rw.ExecuteDMLStatement(ctx, "DROP DATABASE IF EXISTS cellar_it") })
	exec("CREATE DATABASE cellar_it")
	exec("CREATE TABLE cellar_it.t (id INT)")
	// the hole in a keyword scan: a select that writes
	exec("CREATE FUNCTION cellar_it.bump() RETURNS INT MODIFIES SQL DATA BEGIN INSERT INTO cellar_it.t VALUES (1); RETURN 1; END")
	count := func() string {
		t.Helper()
		rows, _, err := rw.ExecuteQuery(ctx, "SELECT COUNT(*) FROM cellar_it.t", 0)
		if err != nil || len(rows) != 2 {
			t.Fatalf("count: rows=%v err=%v", rows, err)
		}
		return rows[1][0]
	}
	if _, _, err := rw.ExecuteQuery(ctx, "SELECT cellar_it.bump()", 0); err != nil || count() != "1" {
		t.Fatalf("fixture: the function must write on a normal connection (err=%v, rows=%s)", err, count())
	}

	ro := mysqlIntegration(t, true)
	if err := ro.ReadOnlyErr(); err != nil {
		t.Fatalf("the server refused read-only mode: %v", err)
	}
	if IsQueryMutation("SELECT cellar_it.bump()") {
		t.Fatal("the scan now catches this statement: pick another that it lets through")
	}
	// more statements than the pool hands one connection: every connection must be read only, not the first
	for i := 0; i < 8; i++ {
		if _, _, err := ro.ExecuteQuery(ctx, "SELECT cellar_it.bump()", 0); err == nil || !strings.Contains(strings.ToLower(err.Error()), "read only") {
			t.Fatalf("a writing function on a read-only connection: err = %v, want the server to refuse it", err)
		}
	}
	if _, err := ro.ExecuteDMLStatement(ctx, "INSERT INTO cellar_it.t VALUES (2)"); err == nil {
		t.Error("an insert on a read-only connection must fail on the server")
	}
	if got := count(); got != "1" {
		t.Errorf("rows after the read-only attempts = %s, want 1", got)
	}
	if rows, _, err := ro.ExecuteQuery(ctx, "SELECT id FROM cellar_it.t", 0); err != nil || len(rows) != 2 {
		t.Errorf("reading on a read-only connection: rows=%v err=%v", rows, err)
	}
	if _, err := ro.GetTables("cellar_it"); err != nil {
		t.Errorf("browsing on a read-only connection: %v", err)
	}
}
