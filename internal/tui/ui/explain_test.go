package ui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/bearded-giant/cellar/internal/tui/types"
)

func planMsg() types.QueryExecutedMsg {
	return types.QueryExecutedMsg{
		Query: "SELECT 1", IsSelect: true, Plan: true, Total: 2,
		Rows: [][]string{{"QUERY PLAN"}, {"Seq Scan on t"}, {"  Filter: (x = 1)"}},
	}
}

func TestExplainKeys(t *testing.T) {
	m := editorWithUnrunText(t)
	for _, k := range []rune{'e', 'a'} {
		res, cmd := m.Update(altKey(k))
		got := res.(Model)
		if cmd == nil || !got.QueryRunning {
			t.Errorf("alt+%c: cmd=%v running=%v", k, cmd != nil, got.QueryRunning)
		}
		if text := got.EditorArea.Value(); text != "SELECT typed_not_run" {
			t.Errorf("alt+%c changed the buffer: %q", k, text)
		}
	}

	m.QueryRunning = true
	if _, cmd := m.Update(altKey('e')); cmd != nil {
		t.Error("alt+e must wait for the running query")
	}
}

func TestPlanResult_OpensTheViewer(t *testing.T) {
	m := editorWithUnrunText(t)
	m.QueryRunning = true
	res, _ := m.Update(planMsg())
	m = res.(Model)

	if m.Screen != types.ScreenCellView || !m.CellViewPlan {
		t.Fatalf("screen=%v plan=%v, want the full-screen viewer in plan mode", m.Screen, m.CellViewPlan)
	}
	if len(m.CellViewLines) != 2 || m.CellViewLines[1] != "  Filter: (x = 1)" {
		t.Errorf("lines = %q, want every plan line with its indent", m.CellViewLines)
	}
	if view := m.viewCellView(); !strings.Contains(view, "Query plan") || strings.Contains(view, "Cell:") {
		t.Errorf("viewer title is not the plan's:\n%s", view)
	}
	if len(m.Browse.Rows) != 2 {
		t.Errorf("the plan must also sit in the results grid, have %d rows", len(m.Browse.Rows))
	}

	res, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = res.(Model)
	if m.Screen != types.ScreenEditor {
		t.Fatalf("esc left the viewer on screen %v, want the editor", m.Screen)
	}
	res, _ = m.openCellView()
	if res.(Model).CellViewPlan {
		t.Error("a cell opened after a plan must not be shown as a plan")
	}
}

func TestPlanResult_DoesNotTakeOverAModal(t *testing.T) {
	m := editorWithUnrunText(t)
	m.QueryRunning = true
	m.GridReturnScreen = types.ScreenEditor
	m.Screen = types.ScreenHelp
	res, _ := m.Update(planMsg())
	if got := res.(Model).Screen; got != types.ScreenHelp {
		t.Errorf("a plan landing under a modal switched the screen to %v", got)
	}
}

func TestPalette_Explain(t *testing.T) {
	c := lookupPaletteCommand("explain")
	if c == nil {
		t.Fatal("no :explain command")
	}
	m := editorWithUnrunText(t)
	for _, args := range [][]string{nil, {"analyze"}, {"ANALYZE"}} {
		next, cmd, keep := c.run(m, args)
		if cmd == nil || keep || !next.QueryRunning {
			t.Errorf(":explain %v: cmd=%v keep=%v running=%v", args, cmd != nil, keep, next.QueryRunning)
		}
	}
	if next, cmd, keep := c.run(m, []string{"verbose"}); cmd != nil || !keep || next.CommandErr == "" {
		t.Errorf(":explain verbose: cmd=%v keep=%v err=%q, want a usage error", cmd != nil, keep, next.CommandErr)
	}
	if next, cmd, _ := c.run(browseModel(), nil); cmd != nil || next.QueryRunning {
		t.Error(":explain outside the editor must not run anything")
	}
}

func TestQueryExecuted_StatusCarriesTheDuration(t *testing.T) {
	cases := []struct {
		msg  types.QueryExecutedMsg
		want string
	}{
		{types.QueryExecutedMsg{IsSelect: true, Rows: [][]string{{"x"}, {"1"}}, Elapsed: 13 * time.Millisecond}, "Query OK — 1 rows in 13ms"},
		{types.QueryExecutedMsg{IsSelect: true, Rows: [][]string{{"x"}, {"1"}}, Truncated: true, Elapsed: 1234 * time.Millisecond}, "Query OK — first 1 rows in 1.234s (capped; QueryRowLimit in config raises it)"},
		{types.QueryExecutedMsg{Info: "2 rows affected", Elapsed: 400 * time.Microsecond}, "DML: 2 rows affected in 400µs"},
		{types.QueryExecutedMsg{IsSelect: true, Rows: [][]string{{"x"}, {"1"}}}, "Query OK — 1 rows"},
	}
	for _, c := range cases {
		m := editorWithUnrunText(t)
		m.QueryRunning = true
		res, _ := m.handleQueryExecutedMsg(c.msg)
		if got := res.(Model).StatusMsg; got != c.want {
			t.Errorf("StatusMsg = %q, want %q", got, c.want)
		}
	}
}
