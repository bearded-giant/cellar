package ui

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/bearded-giant/cellar/drivers"
	"github.com/bearded-giant/cellar/internal/tui/types"
)

func routineTree() browseState {
	return browseState{
		UseSchemas: true,
		Databases:  []string{"app"},
		Expanded:   map[string]bool{"app": true, "app" + treeKeySep + "public": true},
		TablesByDB: map[string]map[string][]string{"app": {"public": {"orders"}}},
		FuncsByDB:  map[string]map[string][]string{"app": {"public": {"add(text, text)", "add(integer, integer)"}, "util": {"slugify(text)"}}},
		ProcsByDB:  map[string]map[string][]string{"app": {"public": {"touch(integer)"}}},
	}
}

func labels(nodes []treeNode) []string {
	out := make([]string, len(nodes))
	for i, n := range nodes {
		out[i] = n.Label
	}
	return out
}

func TestFlattenTree_RoutineGroups(t *testing.T) {
	b := routineTree()
	if got, want := labels(flattenTree(b)), []string{"app", "public", "orders", "functions", "procedures", "util"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("collapsed groups: nodes = %q, want %q (a schema holding only functions still shows)", got, want)
	}

	public := "app" + treeKeySep + "public"
	b.Expanded[public+treeKeySep+treeKeySep+"functions"] = true
	b.Expanded[public+treeKeySep+treeKeySep+"procedures"] = true
	nodes := flattenTree(b)
	fn, ok := findNode(nodes, "add(integer, integer)", kindFunction)
	if !ok || fn.Table != "public.add(integer, integer)" || fn.DB != "app" || fn.Depth != 3 {
		t.Errorf("function node = %+v ok=%v", fn, ok)
	}
	if proc, ok := findNode(nodes, "touch(integer)", kindProcedure); !ok || proc.Table != "public.touch(integer)" {
		t.Errorf("procedure node = %+v ok=%v", proc, ok)
	}
	if _, ok := findNode(nodes, "add(text, text)", kindFunction); !ok {
		t.Error("an overload must have its own node")
	}

	b = routineTree()
	b.TreeFilter = "slug"
	if got, want := labels(flattenTree(b)), []string{"app", "util", "functions", "slugify(text)"}; !reflect.DeepEqual(got, want) {
		t.Errorf("filtered nodes = %q, want %q", got, want)
	}
}

func TestRoutinesLoaded_FillTheTree(t *testing.T) {
	m := browseModel()
	m.Browse.Databases = []string{"app"}
	m.Browse.Expanded["app"] = true
	m.Browse.TablesByDB["app"] = map[string][]string{"main": {"orders"}}
	res, _ := m.Update(types.RoutinesLoadedMsg{DB: "app", Functions: map[string][]string{"main": {"f()"}}, Procedures: map[string][]string{"main": {"p()"}}})
	m = res.(Model)
	if _, ok := findNode(m.Browse.Nodes, "functions", kindGroup); !ok {
		t.Errorf("no functions group after the load: %q", labels(m.Browse.Nodes))
	}
	if _, ok := findNode(m.Browse.Nodes, "procedures", kindGroup); !ok {
		t.Errorf("no procedures group after the load: %q", labels(m.Browse.Nodes))
	}
	if tab := m.freshTab(); tab.FuncsByDB["app"] == nil || tab.ProcsByDB["app"] == nil {
		t.Error("a new tab must share the loaded routines")
	}

	res, _ = m.Update(types.RoutinesLoadedMsg{DB: "app", Err: errors.New("permission denied")})
	failed := res.(Model)
	if failed.Browse.GridErr != "" || !strings.Contains(failed.StatusMsg, "permission denied") {
		t.Errorf("a failed load: GridErr=%q status=%q, want the status line only", failed.Browse.GridErr, failed.StatusMsg)
	}
	if failed.Browse.FuncsByDB["app"] == nil {
		t.Error("a failed reload must keep what was loaded")
	}
}

func TestRoutineNode_OpensItsDefinition(t *testing.T) {
	for _, key := range []tea.KeyPressMsg{{Code: tea.KeyEnter}, {Code: 'i', Text: "i"}} {
		m := browseModel()
		m.Width, m.Height = 100, 30
		m.ActiveDriver = &drivers.SQLite{}
		m.Focus = types.FocusTree
		m.Browse.Nodes = []treeNode{{Label: "touch(integer)", Kind: kindProcedure, DB: "app", Group: "public", Table: "public.touch(integer)"}}
		res, cmd := m.Update(key)
		m = res.(Model)
		if !m.InspOpen || cmd == nil || m.InspRoutine != "procedure" || m.InspTarget != "public.touch(integer)" || len(m.InspTabs) != 1 {
			t.Fatalf("%v: open=%v cmd=%v routine=%q target=%q tabs=%d", key, m.InspOpen, cmd != nil, m.InspRoutine, m.InspTarget, len(m.InspTabs))
		}
		if view := m.renderInspector(); !strings.Contains(view, "procedure") || !strings.Contains(view, "Definition") {
			t.Errorf("inspector does not name the procedure and its tab:\n%s", view)
		}

		res, _ = m.Update(types.RoutineDefinitionLoadedMsg{Name: "public.other()", Definition: "CREATE PROCEDURE other"})
		if res.(Model).InspTabs[0].loaded {
			t.Error("a definition for another routine must be dropped")
		}
		res, _ = m.Update(types.RoutineDefinitionLoadedMsg{Name: "public.touch(integer)", Definition: "CREATE PROCEDURE touch\nAS $$ BEGIN NULL; END $$"})
		m = res.(Model)
		if tab := m.InspTabs[0]; !tab.loaded || len(tab.lines) != 2 || !strings.HasPrefix(tab.raw, "CREATE PROCEDURE touch") {
			t.Errorf("tab = %+v, want the source in it", tab)
		}

		res, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		m = res.(Model)
		if m.InspOpen || m.InspRoutine != "" {
			t.Error("esc must close the inspector and forget the routine")
		}
		res, _ = m.openInspector("app", "public.orders", "orders", false)
		if got := res.(Model); got.InspRoutine != "" || len(got.InspTabs) != 4 {
			t.Errorf("a table inspected after a routine: routine=%q tabs=%d", got.InspRoutine, len(got.InspTabs))
		}
	}
}

type refusedReadOnlyDriver struct {
	drivers.Driver
	err error
}

func (d refusedReadOnlyDriver) ReadOnlyErr() error { return d.err }

func TestConnected_SaysWhenTheServerRefusedReadOnly(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{{errors.New("unknown system variable"), true}, {nil, false}} {
		m := browseModel()
		res, _ := m.Update(types.ConnectedMsg{Driver: refusedReadOnlyDriver{Driver: &drivers.SQLite{}, err: c.err}})
		got := res.(Model).StatusMsg
		if strings.Contains(got, "statement check only") != c.want {
			t.Errorf("ReadOnlyErr=%v: status = %q", c.err, got)
		}
	}
}
