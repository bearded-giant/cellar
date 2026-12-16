package commands

import (
	"context"
	"testing"

	"github.com/bearded-giant/cellar/internal/tui/types"
)

type explainDriver struct {
	*stubDriver
	query   string
	analyze bool
	calls   int
}

func (d *explainDriver) Explain(_ context.Context, q string, analyze bool) ([]string, error) {
	d.calls++
	d.query, d.analyze = q, analyze
	return []string{"Seq Scan on t", "  Filter: (x = 1)"}, nil
}

func TestExplain_ReturnsThePlanAsAResult(t *testing.T) {
	d := &explainDriver{stubDriver: &stubDriver{}}
	msg := (&Commands{}).Explain(d, "SELECT 1", true, false)().(types.QueryExecutedMsg)
	if msg.Err != nil || !msg.Plan || !msg.IsSelect || msg.Total != 2 {
		t.Fatalf("msg = %+v", msg)
	}
	if len(msg.Rows) != 3 || msg.Rows[0][0] != "QUERY PLAN" || msg.Rows[2][0] != "  Filter: (x = 1)" {
		t.Errorf("rows = %q, want a header and one row per plan line with its indent", msg.Rows)
	}
	if d.query != "SELECT 1" || !d.analyze {
		t.Errorf("driver got query %q analyze %v", d.query, d.analyze)
	}
}

func TestExplain_ReadOnlyRefusesAMutationBeforeTheDriver(t *testing.T) {
	for _, analyze := range []bool{true, false} {
		d := &explainDriver{stubDriver: &stubDriver{}}
		msg := (&Commands{}).Explain(d, "DELETE FROM t", analyze, true)().(types.QueryExecutedMsg)
		if msg.Err == nil || d.calls != 0 {
			t.Errorf("analyze=%v: err=%v driver calls=%d", analyze, msg.Err, d.calls)
		}
	}
}

func TestExplain_NeedsADriverThatCanExplain(t *testing.T) {
	msg := (&Commands{}).Explain(&stubDriver{}, "SELECT 1", false, false)().(types.QueryExecutedMsg)
	if msg.Err == nil || !msg.Plan {
		t.Errorf("msg = %+v, want an error on a driver without Explain", msg)
	}
}
