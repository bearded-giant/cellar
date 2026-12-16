package ui

import (
	"regexp"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"github.com/bearded-giant/cellar/internal/tui/types"
)

// reloadRecords re-fetches the current table page with the active where/sort.
func (m Model) reloadRecords() (tea.Model, tea.Cmd) {
	if m.Browse.Table == "" {
		return m, nil
	}
	return m, m.loadTableCmd(false)
}

// cycleSort rotates the sort on the current column: none -> ASC -> DESC -> none.
func (m Model) cycleSort() (tea.Model, tea.Cmd) {
	if m.Browse.Table == "" || len(m.Browse.Columns) == 0 {
		return m, nil
	}
	// a reload can shrink the column set under the cursor
	if m.Browse.ColCursor < 0 || m.Browse.ColCursor >= len(m.Browse.Columns) {
		return m, nil
	}
	col := m.quoteIdent(m.Browse.Columns[m.Browse.ColCursor])
	switch m.Browse.Sort {
	case col + " ASC":
		m.Browse.Sort = col + " DESC"
	case col + " DESC":
		m.Browse.Sort = ""
	default:
		m.Browse.Sort = col + " ASC"
	}
	m.Browse.Offset = 0
	m.Browse.RowCursor = 0
	return m.reloadRecords()
}

// ---- Filter (WHERE clause) ----

// a bare prefix test would take a column such as where_id for the keyword
var whereKeyword = regexp.MustCompile(`(?i)^where\b`)

func (m Model) openFilter() (tea.Model, tea.Cmd) {
	if m.Browse.Table == "" {
		return m, nil
	}
	ti := textinput.New()
	ti.SetValue(m.Browse.Where)
	ti.Placeholder = "WHERE id > 100"
	ti.SetWidth(50)
	ti.Focus()
	ti.CursorEnd()
	m.FilterInput = ti
	m.Screen = types.ScreenFilter
	return m, nil
}

func (m Model) handleFilterScreen(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.Screen = m.GridReturnScreen
		return m, nil
	case "enter":
		where := strings.TrimSpace(m.FilterInput.Value())
		if where != "" && !whereKeyword.MatchString(where) {
			where = "WHERE " + where
		}
		m.Browse.Where = where
		m.Browse.Offset = 0
		m.Browse.RowCursor = 0
		m.Screen = m.GridReturnScreen
		return m.reloadRecords()
	}
	var cmd tea.Cmd
	m.FilterInput, cmd = m.FilterInput.Update(msg)
	return m, cmd
}

func (m Model) viewFilter() string {
	body := titleStyle.Render("Filter") + "\n\n" +
		keyStyle.Render("WHERE clause (blank clears):") + "\n" +
		m.FilterInput.View() + "\n\n" +
		helpStyle.Render("enter:apply  esc:cancel")
	return m.renderModal(body)
}
