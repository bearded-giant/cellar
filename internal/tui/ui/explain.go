package ui

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/bearded-giant/cellar/drivers"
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
	plan := make([]string, 0, len(rows))
	for _, row := range rows {
		if len(row) > 0 {
			plan = append(plan, row[0])
		}
	}
	return m.openTextView("Query plan", plan)
}

func (m Model) openTextView(title string, text []string) Model {
	m.CellViewLines = nil
	for _, t := range text {
		for _, line := range strings.Split(t, "\n") {
			m.CellViewLines = append(m.CellViewLines, printable(line, false))
		}
	}
	m.CellViewScroll = 0
	m.CellViewTitle = title
	m.Screen = types.ScreenCellView
	return m
}

func (m Model) openNotices() (tea.Model, tea.Cmd) {
	if m.Screen != types.ScreenEditor {
		m.StatusMsg = "Notices are shown in the SQL editor"
		return m, nil
	}
	var notices []string
	if n, ok := m.ActiveDriver.(drivers.Noticer); ok {
		notices = n.Notices()
	}
	if len(notices) == 0 {
		m.StatusMsg = "No notices from the last statement"
		return m, nil
	}
	return m.openTextView("Notices", notices), nil
}

const noticeStatusWidth = 80

func noticeSuffix(notices []string) string {
	if len(notices) == 0 {
		return ""
	}
	first, more, _ := strings.Cut(notices[0], "\n")
	first = truncateRunes(printable(first, false), noticeStatusWidth)
	// the hint leads: a narrow pane cuts the line at its right edge
	if len(notices) > 1 || more != "" {
		return " — alt+n shows all — " + first
	}
	return " — " + first
}
