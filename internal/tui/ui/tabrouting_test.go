package ui

import (
	"testing"

	"github.com/bearded-giant/cellar/internal/tui/types"
)

func recordsMsg(table string, rows ...[]string) types.RecordsLoadedMsg {
	return types.RecordsLoadedMsg{Table: table, Rows: append([][]string{{"id"}}, rows...), Total: len(rows)}
}

// twoTabs returns a model with tab 0 mid-load on `first` and tab 1 active on `second`.
func twoTabs(t *testing.T, first, second string) (Model, int, int) {
	t.Helper()
	m := newTestModel()
	m.initBrowse(nil)

	m.Browse.Table, m.Browse.Label = first, first
	_ = m.loadTableCmd(true)
	firstID := m.Browse.LoadID

	m.saveActiveTab()
	m.Tabs = append(m.Tabs, m.freshTab())
	m.TabActive = 1
	m.Browse = m.Tabs[1]
	m.Browse.Table, m.Browse.Label = second, second
	_ = m.loadTableCmd(true)
	return m, firstID, m.Browse.LoadID
}

func TestLateRecordsReachTheirBackgroundTab(t *testing.T) {
	m, firstID, _ := twoTabs(t, "public.users", "public.orders")
	m.StatusMsg = "active tab status"

	next, _ := m.Update(tabMsg{id: firstID, msg: recordsMsg("public.users", []string{"1"}, []string{"2"})})
	m = next.(Model)

	if bg := m.Tabs[0]; bg.GridLoading || len(bg.Rows) != 2 || bg.Total != 2 {
		t.Errorf("background tab: loading=%v rows=%v total=%d, want the 2 loaded rows", bg.GridLoading, bg.Rows, bg.Total)
	}
	if !m.Browse.GridLoading || len(m.Browse.Rows) != 0 || m.Browse.Table != "public.orders" {
		t.Errorf("active tab was disturbed: loading=%v rows=%v table=%q", m.Browse.GridLoading, m.Browse.Rows, m.Browse.Table)
	}
	if m.StatusMsg != "active tab status" {
		t.Errorf("StatusMsg = %q, a background load must not rewrite it", m.StatusMsg)
	}
}

func TestTwoTabsOnTheSameTableKeepTheirOwnResults(t *testing.T) {
	m, firstID, secondID := twoTabs(t, "public.users", "public.users")

	next, _ := m.Update(tabMsg{id: firstID, msg: recordsMsg("public.users", []string{"from-tab-0"})})
	m = next.(Model)
	if len(m.Browse.Rows) != 0 {
		t.Fatalf("tab 0's result landed in the active tab: %v", m.Browse.Rows)
	}

	next, _ = m.Update(tabMsg{id: secondID, msg: recordsMsg("public.users", []string{"from-tab-1"})})
	m = next.(Model)
	if len(m.Browse.Rows) != 1 || m.Browse.Rows[0][0] != "from-tab-1" || m.Tabs[0].Rows[0][0] != "from-tab-0" {
		t.Errorf("active rows = %v, tab 0 rows = %v", m.Browse.Rows, m.Tabs[0].Rows)
	}
}

func TestSupersededPageLoadIsDropped(t *testing.T) {
	m := newTestModel()
	m.initBrowse(nil)
	m.Browse.Table, m.Browse.Label = "public.users", "users"
	_ = m.loadTableCmd(false)
	stale := m.Browse.LoadID
	_ = m.loadTableCmd(false) // the user paged again before the first page returned

	next, _ := m.Update(tabMsg{id: stale, msg: recordsMsg("public.users", []string{"old page"})})
	m = next.(Model)
	if !m.Browse.GridLoading || len(m.Browse.Rows) != 0 {
		t.Errorf("a superseded page was applied: loading=%v rows=%v", m.Browse.GridLoading, m.Browse.Rows)
	}
}

func TestPrimaryKeySurvivesALaterPageLoad(t *testing.T) {
	m := newTestModel()
	m.initBrowse(nil)
	m.Browse.Table, m.Browse.Label = "public.users", "users"
	_ = m.loadTableCmd(true)
	nav := m.Browse.NavID
	_ = m.loadTableCmd(false) // paging bumps LoadID but not NavID

	next, _ := m.Update(tabMsg{id: nav, nav: true, msg: types.PrimaryKeyLoadedMsg{Table: "public.users", Columns: []string{"id"}}})
	m = next.(Model)
	if len(m.Browse.PkColumns) != 1 || m.Browse.PkColumns[0] != "id" {
		t.Errorf("PkColumns = %v, the key lookup from the table open must still land", m.Browse.PkColumns)
	}
}
