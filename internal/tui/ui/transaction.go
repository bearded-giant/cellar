package ui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/bearded-giant/cellar/internal/tui/types"
)

func (m Model) endTransaction(commit bool) (tea.Model, tea.Cmd) {
	if m.txState() == "" {
		m.StatusMsg = "No open transaction"
		return m, nil
	}
	// the session runs one statement at a time: this would queue behind the query and outlive its esc
	if m.QueryRunning {
		m.StatusMsg = "Query already running — esc cancels"
		return m, nil
	}
	return m, m.Cmds.EndTransaction(m.ActiveDriver, commit)
}

func (m Model) handleTransactionEndedMsg(msg types.TransactionEndedMsg) (tea.Model, tea.Cmd) {
	switch {
	case msg.Err != nil:
		m.StatusMsg = "Error: " + msg.Err.Error()
	case msg.Committed:
		m.StatusMsg = "Transaction committed"
	case msg.Commit:
		m.StatusMsg = "Transaction rolled back: a statement in it had failed"
	default:
		m.StatusMsg = "Transaction rolled back"
	}
	return m, nil
}
