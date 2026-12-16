package commands

import (
	"testing"
	"time"

	"github.com/bearded-giant/cellar/drivers"
	"github.com/bearded-giant/cellar/internal/tui/config"
	"github.com/bearded-giant/cellar/internal/tui/types"
	"github.com/bearded-giant/cellar/models"
)

type failedTxDriver struct{ *stubDriver }

func (failedTxDriver) TxStatus() string { return "failed" }

func TestEndTransaction_SendsTheFixedStatement(t *testing.T) {
	stub := &stubDriver{}
	c := &Commands{}

	msg := c.EndTransaction(stub, true)().(types.TransactionEndedMsg)
	if stub.ranDML != "COMMIT" || !msg.Commit || !msg.Committed || msg.Err != nil {
		t.Errorf("commit: ran %q, msg %+v", stub.ranDML, msg)
	}
	msg = c.EndTransaction(stub, false)().(types.TransactionEndedMsg)
	if stub.ranDML != "ROLLBACK" || msg.Commit || msg.Committed || msg.Err != nil {
		t.Errorf("rollback: ran %q, msg %+v", stub.ranDML, msg)
	}
}

func TestEndTransaction_CommitOnAFailedTransactionReportsTheRollback(t *testing.T) {
	stub := &stubDriver{}
	msg := (&Commands{}).EndTransaction(failedTxDriver{stub}, true)().(types.TransactionEndedMsg)
	if stub.ranDML != "COMMIT" || msg.Committed {
		t.Errorf("ran %q, msg %+v: the server rolls a failed transaction back on COMMIT", stub.ranDML, msg)
	}
}

func TestConnect_PassesTheStatementTimeoutToTheDriver(t *testing.T) {
	conn := models.Connection{Name: "p", URL: "postgres://u@127.0.0.1/app", Provider: drivers.DriverPostgres}
	for seconds, want := range map[int]time.Duration{30: 30 * time.Second, 0: 0, -5: 0} {
		stub := &stubDriver{stmtTimeout: time.Hour}
		c := New(&config.Config{AppConfig: &models.AppConfig{StatementTimeout: seconds}})
		c.DriverFor = func(string) drivers.Driver { return stub }
		c.Connect(conn)()
		if stub.stmtTimeout != want {
			t.Errorf("StatementTimeout = %d: driver got %v, want %v", seconds, stub.stmtTimeout, want)
		}
	}
}
