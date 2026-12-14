package helpers

import (
	"context"
	"os"
	"testing"

	"github.com/bearded-giant/cellar/drivers"
)

// Skipped unless CELLAR_PG_URL is set (see drivers/postgres_integration_test.go).
// Proves a Postgres connection rides the SSH client directly, with no loopback
// listener, and comes back after the bastion session drops.
func TestIntegration_PostgresThroughSSHDialer(t *testing.T) {
	url := os.Getenv("CELLAR_PG_URL")
	if url == "" {
		t.Skip("CELLAR_PG_URL not set")
	}
	tunnel, srv, _ := openTestDialer(t)

	pg := &drivers.Postgres{}
	pg.SetDialFunc(tunnel.DialContext)
	if err := pg.Connect(url); err != nil {
		t.Fatalf("connect through the ssh dialer: %v", err)
	}
	t.Cleanup(func() { _ = pg.Close() })

	if _, err := pg.GetDatabases(); err != nil {
		t.Fatalf("GetDatabases: %v", err)
	}
	rows, _, err := pg.ExecuteQuery(context.Background(), "SELECT 41 + 1", 0)
	if err != nil || len(rows) != 2 || rows[1][0] != "42" {
		t.Fatalf("editor query: rows = %v err = %v", rows, err)
	}

	first := tunnel.client()
	srv.DropSessions()
	_ = first.Wait()

	if _, err := pg.GetDatabases(); err != nil {
		t.Errorf("metadata after the bastion session dropped: %v", err)
	}
	rows, _, err = pg.ExecuteQuery(context.Background(), "SELECT 1", 0)
	if err != nil || len(rows) != 2 {
		t.Errorf("editor query after the drop: rows = %v err = %v", rows, err)
	}
	if tunnel.client() == first {
		t.Error("expected the tunnel to have redialed the bastion")
	}
}
