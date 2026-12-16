package ui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestCommentToggle_LeavesThePreviousStatementAlone(t *testing.T) {
	m := browseModel()
	m.Width, m.Height = 100, 30
	res, _ := m.openQueryInEditor("select 1;\nselect 2;", "", "")
	m = res.(Model)
	m.EditorArea.setCursor(1, 3)
	res, _ = m.Update(tea.KeyPressMsg{Code: '/', Mod: tea.ModCtrl})
	if got := res.(Model).EditorArea.Value(); got != "select 1;\n-- select 2;" {
		t.Errorf("after ctrl+/ on line 2: %q", got)
	}
}

func TestCurrentPrefix_NonASCIIIdentifier(t *testing.T) {
	text := "select * from grö"
	if got := currentPrefix(text, len([]rune(text))); got != "grö" {
		t.Errorf("prefix = %q, want the whole word so a completion replaces it", got)
	}
}

func TestLeavingTheWorkspace_ClearsTheRunningQuerysLoadingFlag(t *testing.T) {
	m := browseModel()
	m.Width, m.Height = 100, 30
	res, _ := m.openEditor()
	m = res.(Model)
	m.QueryRunning = true
	m.Browse.GridLoading = true
	res, _ = m.leaveQueryWorkspace()
	if res.(Model).Browse.GridLoading {
		t.Error("the browse grid would show loading for a query whose result gets discarded")
	}
}
