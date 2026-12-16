package ui

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/bearded-giant/cellar/internal/tui/sqlmeta"
	"github.com/bearded-giant/cellar/internal/tui/types"
)

func (m Model) explainStatement(analyze bool) (tea.Model, tea.Cmd) {
	if m.Screen != types.ScreenEditor {
		m.StatusMsg = "Explain works in the SQL editor"
		return m, nil
	}
	if m.QueryRunning {
		m.StatusMsg = "Query already running — esc cancels"
		return m, nil
	}
	m.EditorContent = m.EditorArea.Value()
	query := sqlmeta.StatementAt(m.EditorContent, m.EditorArea.cursorOffset())
	if strings.TrimSpace(query) == "" {
		return m, nil
	}
	m.dismissCompletions()
	m.Browse.GridLoading = true
	m.QueryRunning = true
	m.StatusMsg = "Explaining… esc cancels"
	readOnly := m.CurrentConn != nil && m.CurrentConn.ReadOnly
	return m, tea.Batch(
		m.Cmds.Explain(m.ActiveDriver, query, analyze, readOnly),
		m.autosaveQueryState(),
		m.Spinner.Tick,
	)
}

func (m Model) openPlanView(rows [][]string) Model {
	m.CellViewLines = make([]string, 0, len(rows))
	for _, row := range rows {
		if len(row) > 0 {
			m.CellViewLines = append(m.CellViewLines, printable(row[0], false))
		}
	}
	m.CellViewScroll = 0
	m.CellViewPlan = true
	m.Screen = types.ScreenCellView
	return m
}
