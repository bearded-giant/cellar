package ui

import (
	"testing"

	"github.com/bearded-giant/cellar/drivers"
	"github.com/bearded-giant/cellar/internal/tui/types"
)

func TestDatabasesLoaded_QueuedBehindADisconnectIsDropped(t *testing.T) {
	m := gridModel()
	res, _ := m.disconnectBrowse()
	res, cmd := res.(Model).Update(types.DatabasesLoadedMsg{Databases: []string{"only"}})
	if cmd != nil || len(res.(Model).Browse.Databases) != 0 {
		t.Error("a database list must not land after the disconnect")
	}
}

func TestDatabasesLoaded_ReachesATabOpenedBeforeIt(t *testing.T) {
	m := browseModel()
	m.ActiveDriver = &drivers.SQLite{}
	res, _ := m.openSelectedInNewTab()
	res, _ = res.(Model).Update(types.DatabasesLoadedMsg{Databases: []string{"a", "b"}})
	res, _ = res.(Model).switchTab(-1)
	if got := res.(Model).Browse.Databases; len(got) != 2 {
		t.Errorf("the first tab kept an empty database list: %v", got)
	}
}
