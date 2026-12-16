package ui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/bearded-giant/cellar/drivers"
	"github.com/bearded-giant/cellar/internal/tui/types"
)

func editorWithUnrunText(t *testing.T) Model {
	t.Helper()
	m := browseModel()
	m.Width, m.Height = 100, 30
	m.ActiveDriver = &drivers.SQLite{}
	res, _ := m.openEditor()
	m = res.(Model)
	m.EditorArea = m.newEditorArea("SELECT typed_not_run")
	return m
}

func TestQueryState_KeepsUnrunTextUnderAModal(t *testing.T) {
	for _, k := range []tea.KeyPressMsg{{Code: 'q', Mod: tea.ModCtrl}, {Code: 'g', Mod: tea.ModCtrl}} {
		m := editorWithUnrunText(t)
		res, _ := m.Update(k)
		snap := res.(Model).queryStateSnapshot()
		if len(snap.Tabs) != 1 || snap.Tabs[0].SQL != "SELECT typed_not_run" {
			t.Errorf("after %s the buffer to persist is %+v", k.String(), snap.Tabs)
		}
	}
}

func TestGeneratedSQL_KeepsUnrunText(t *testing.T) {
	m := editorWithUnrunText(t)
	m.Browse.Table, m.Browse.TableDB, m.Browse.Label = "widgets", "app", "widgets"
	m.Browse.Columns = []string{"id"}
	m.Browse.Rows = [][]string{{"1"}}
	m.Focus = types.FocusGrid
	res, _ := m.Update(tea.KeyPressMsg{Code: 'd', Text: "d"})
	got := res.(Model).EditorArea.Value()
	if !strings.Contains(got, "SELECT typed_not_run") || !strings.Contains(got, "DELETE FROM") {
		t.Errorf("editor after d on the results pane: %q", got)
	}
}

func TestResize_UnderAModalReachesTheEditor(t *testing.T) {
	m := editorWithUnrunText(t)
	m.Screen = types.ScreenHelp
	res, _ := m.Update(tea.WindowSizeMsg{Width: 60, Height: 30})
	m = res.(Model)
	if ew, _, _ := m.queryLayout(); m.EditorArea.Width() != ew {
		t.Errorf("editor width %d after a resize to a %d-col layout", m.EditorArea.Width(), ew)
	}
}

func TestEditorLive_NotAfterDisconnect(t *testing.T) {
	m := editorWithUnrunText(t)
	res, _ := m.disconnectBrowse()
	m = res.(Model)
	m.Screen = types.ScreenAddConnection
	if m.editorLive() {
		t.Fatal("a reset editor must not count as live")
	}
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 30})
}
