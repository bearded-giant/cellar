package ui

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/bearded-giant/cellar/internal/tui/types"
)

func altKey(r rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: r, Mod: tea.ModAlt} }

func TestTransactionKeys(t *testing.T) {
	m := browseModel()
	m.Width, m.Height = 100, 30
	res, _ := m.openEditor()
	m = res.(Model)

	m.ActiveDriver = txDriver{status: ""}
	res, cmd := m.Update(altKey('c'))
	if cmd != nil || res.(Model).StatusMsg != "No open transaction" {
		t.Errorf("alt+c with nothing open: cmd=%v status=%q", cmd != nil, res.(Model).StatusMsg)
	}

	for _, status := range []string{"open", "failed"} {
		m.ActiveDriver = txDriver{status: status}
		for _, k := range []rune{'c', 'r'} {
			if _, cmd := m.Update(altKey(k)); cmd == nil {
				t.Errorf("alt+%c did nothing with a %s transaction", k, status)
			}
		}
	}

	m.QueryRunning = true
	if _, cmd := m.Update(altKey('c')); cmd != nil {
		t.Error("alt+c must wait for the running query")
	}
}

func TestTransactionKeys_LeaveTheBufferAlone(t *testing.T) {
	m := editorWithUnrunText(t)
	m.ActiveDriver = txDriver{status: "open"}
	res, _ := m.Update(altKey('r'))
	if got := res.(Model).EditorArea.Value(); got != "SELECT typed_not_run" {
		t.Errorf("alt+r changed the buffer: %q", got)
	}
}

func TestTransactionEnded_StatusLine(t *testing.T) {
	cases := []struct {
		msg  types.TransactionEndedMsg
		want string
	}{
		{types.TransactionEndedMsg{Commit: true, Committed: true}, "Transaction committed"},
		{types.TransactionEndedMsg{}, "Transaction rolled back"},
		{types.TransactionEndedMsg{Commit: true}, "Transaction rolled back: a statement in it had failed"},
		{types.TransactionEndedMsg{Commit: true, Err: errors.New("boom")}, "Error: boom"},
	}
	for _, c := range cases {
		res, _ := browseModel().Update(c.msg)
		if got := res.(Model).StatusMsg; got != c.want {
			t.Errorf("%+v: status %q, want %q", c.msg, got, c.want)
		}
	}
}

func TestPalette_CommitAndRollback(t *testing.T) {
	for _, name := range []string{"commit", "rollback"} {
		c := lookupPaletteCommand(name)
		if c == nil {
			t.Fatalf("no :%s command", name)
		}
		m := browseModel()
		m.ActiveDriver = txDriver{status: "open"}
		if _, cmd, keep := c.run(m, nil); cmd == nil || keep {
			t.Errorf(":%s with a transaction open: cmd=%v keep=%v", name, cmd != nil, keep)
		}
		m.ActiveDriver = txDriver{}
		next, cmd, _ := c.run(m, nil)
		if cmd != nil || !strings.Contains(next.StatusMsg, "No open transaction") {
			t.Errorf(":%s with nothing open: cmd=%v status=%q", name, cmd != nil, next.StatusMsg)
		}
	}
}
