package ui

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/bearded-giant/cellar/internal/tui/types"
	"github.com/bearded-giant/cellar/models"
)

func namedKey(s string) tea.KeyPressMsg {
	switch s {
	case "esc":
		return key(tea.KeyEscape)
	case "enter":
		return key(tea.KeyEnter)
	}
	return tea.KeyPressMsg{Code: []rune(s)[0], Text: s}
}

func connectingModel() Model {
	m := newTestModel()
	m.Connections = []models.Connection{{Name: "a"}, {Name: "b"}}
	m.Screen = types.ScreenConnections
	m.Connecting = true
	m.Loading = true
	m.ConnectingTo = "a"
	return m
}

func TestKeysAreInertWhileConnecting(t *testing.T) {
	for _, k := range []string{"j", "enter", "d", "e", "a", "t"} {
		m := connectingModel()
		next, cmd := m.Update(namedKey(k))
		nm := next.(Model)
		if nm.Screen != types.ScreenConnections || nm.SelectedConnIdx != 0 || !nm.Connecting {
			t.Errorf("key %q acted behind the connecting modal: screen=%v idx=%d", k, nm.Screen, nm.SelectedConnIdx)
		}
		if cmd != nil {
			t.Errorf("key %q started a command while connecting", k)
		}
	}
}

func TestEscCancelsConnecting(t *testing.T) {
	m := connectingModel()
	pending := m.Cmds.LoadConnections() // unscoped control: must still deliver
	next, _ := m.Update(namedKey("esc"))
	nm := next.(Model)
	if nm.Connecting || nm.Loading {
		t.Error("esc must leave the connecting state")
	}
	if nm.StatusMsg != "Connect canceled" {
		t.Errorf("StatusMsg = %q", nm.StatusMsg)
	}
	if pending() == nil {
		t.Error("canceling a connect must not drop unrelated commands")
	}
}

func TestStartingATestSupersedesTheOneInFlight(t *testing.T) {
	m := newTestModel()
	m.Connections = []models.Connection{{Name: "a", Provider: "bogus"}}
	m.Screen = types.ScreenConnections
	inFlight := m.Cmds.TestConnection(m.Connections[0])
	m.Update(namedKey("t"))
	if msg := inFlight(); msg != nil {
		t.Errorf("the earlier test still delivered %#v", msg)
	}
}

func TestHelpChordIsInertWhileConnecting(t *testing.T) {
	m := connectingModel()
	next, _ := m.Update(tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl})
	if got := next.(Model).Screen; got != types.ScreenConnections {
		t.Errorf("ctrl+g opened screen %v behind the connecting modal", got)
	}
}
