package commands

import (
	"context"
	"testing"
	"time"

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

type slowDriver struct{ *explainDriver }

const slowDriverDelay = 2 * time.Millisecond

func (d slowDriver) ExecuteQuery(ctx context.Context, q string, limit int) ([][]string, int, error) {
	time.Sleep(slowDriverDelay)
	return d.explainDriver.ExecuteQuery(ctx, q, limit)
}

func (d slowDriver) ExecuteDMLStatement(ctx context.Context, q string) (string, error) {
	time.Sleep(slowDriverDelay)
	return d.explainDriver.ExecuteDMLStatement(ctx, q)
}

func (d slowDriver) Explain(ctx context.Context, q string, analyze bool) ([]string, error) {
	time.Sleep(slowDriverDelay)
	return d.explainDriver.Explain(ctx, q, analyze)
}

func TestQueryResults_ReportHowLongTheDriverTook(t *testing.T) {
	c := &Commands{}
	d := slowDriver{&explainDriver{stubDriver: &stubDriver{queryRows: [][]string{{"x"}}}}}
	results := map[string]types.QueryExecutedMsg{
		"select":  c.RunQuery(d, "SELECT 1", false, "")().(types.QueryExecutedMsg),
		"dml":     c.RunQuery(d, "UPDATE t SET x = 1", false, "")().(types.QueryExecutedMsg),
		"explain": c.Explain(d, "SELECT 1", false, false)().(types.QueryExecutedMsg),
	}
	for name, msg := range results {
		if msg.Err != nil || msg.Elapsed < slowDriverDelay {
			t.Errorf("%s: err=%v elapsed=%v, want at least %v", name, msg.Err, msg.Elapsed, slowDriverDelay)
		}
	}
}

type noticeDriver struct{ *explainDriver }

func (noticeDriver) Notices() []string { return []string{"NOTICE: hello"} }

func TestQueryResults_CarryTheServerNotices(t *testing.T) {
	c := &Commands{}
	d := noticeDriver{&explainDriver{stubDriver: &stubDriver{queryRows: [][]string{{"x"}}}}}
	results := map[string]types.QueryExecutedMsg{
		"select":  c.RunQuery(d, "SELECT 1", false, "")().(types.QueryExecutedMsg),
		"dml":     c.RunQuery(d, "UPDATE t SET x = 1", false, "")().(types.QueryExecutedMsg),
		"explain": c.Explain(d, "SELECT 1", false, false)().(types.QueryExecutedMsg),
	}
	for name, msg := range results {
		if len(msg.Notices) != 1 || msg.Notices[0] != "NOTICE: hello" {
			t.Errorf("%s: notices = %q", name, msg.Notices)
		}
	}
	if msg := c.RunQuery(&stubDriver{}, "SELECT 1", false, "")().(types.QueryExecutedMsg); msg.Notices != nil {
		t.Errorf("a driver without notices gave %q", msg.Notices)
	}
}

type routineDriver struct {
	*stubDriver
	procErr error
}

func (routineDriver) SupportsProgramming() bool { return true }
func (routineDriver) GetFunctions(string) (map[string][]string, error) {
	return map[string][]string{"public": {"add(integer, integer)"}}, nil
}
func (d routineDriver) GetProcedures(string) (map[string][]string, error) {
	return map[string][]string{"public": {"touch(integer)"}}, d.procErr
}
func (routineDriver) GetFunctionDefinition(_, name string) (string, error) {
	return "function " + name, nil
}
func (routineDriver) GetProcedureDefinition(_, name string) (string, error) {
	return "procedure " + name, nil
}

func TestLoadRoutines(t *testing.T) {
	c := &Commands{}
	msg := c.LoadRoutines(routineDriver{stubDriver: &stubDriver{}}, "app")().(types.RoutinesLoadedMsg)
	if msg.Err != nil || msg.DB != "app" || len(msg.Functions["public"]) != 1 || len(msg.Procedures["public"]) != 1 {
		t.Errorf("msg = %+v", msg)
	}
	if msg := c.LoadRoutines(&stubDriver{}, "app")().(types.RoutinesLoadedMsg); msg.Err != nil || msg.Functions != nil || msg.DB != "app" {
		t.Errorf("a driver without routines gave %+v, want an empty result", msg)
	}
	failing := routineDriver{stubDriver: &stubDriver{}, procErr: context.DeadlineExceeded}
	if msg := c.LoadRoutines(failing, "app")().(types.RoutinesLoadedMsg); msg.Err == nil {
		t.Error("a failed procedure list must surface")
	}

	d := routineDriver{stubDriver: &stubDriver{}}
	fn := c.LoadRoutineDefinition(d, "app", "public.add(integer, integer)", false)().(types.RoutineDefinitionLoadedMsg)
	if fn.Name != "public.add(integer, integer)" || fn.Definition != "function public.add(integer, integer)" {
		t.Errorf("function definition msg = %+v", fn)
	}
	proc := c.LoadRoutineDefinition(d, "app", "public.touch(integer)", true)().(types.RoutineDefinitionLoadedMsg)
	if proc.Definition != "procedure public.touch(integer)" {
		t.Errorf("procedure definition msg = %+v", proc)
	}
}
