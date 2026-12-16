package ui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/bearded-giant/cellar/internal/state"
	"github.com/bearded-giant/cellar/internal/tui/types"
)

// Query-tab model: the active tab always lives in the EditorArea/EditorContent/
// SavedName/SavedBaseline mirrors (same pattern as m.Browse vs m.Tabs); m.QueryTabs
// holds the snapshots, only as fresh as the last syncActiveQueryTab.

// queryTab is one SQL buffer in the query workspace, distinct from the grid
// browse tabs (m.Tabs).
type queryTab struct {
	Name          string // display name ("untitled" until the save flow names it)
	Content       string
	SavedName     string
	SavedBaseline string
	Row, Col      int // cursor position, restored on tab switch / reopen
}

// ensureQueryTabs seeds the tab set from the live editor fields on first use.
func (m *Model) ensureQueryTabs() {
	if len(m.QueryTabs) == 0 {
		m.QueryTabs = []queryTab{{
			Name:          "untitled",
			Content:       m.EditorContent,
			SavedName:     m.SavedName,
			SavedBaseline: m.SavedBaseline,
		}}
		m.QueryTabActive = 0
	}
	if m.QueryTabActive >= len(m.QueryTabs) {
		m.QueryTabActive = len(m.QueryTabs) - 1
	}
}

// the text box, not EditorContent, holds the truth on the editor screen and under a modal opened over it:
// a disconnect or quit from there must still persist what was typed and never run
func (m Model) editorLive() bool {
	if len(m.EditorArea.lines) == 0 {
		return false
	}
	if m.Screen == types.ScreenEditor {
		return true
	}
	return m.GridReturnScreen == types.ScreenEditor &&
		m.Screen != types.ScreenBrowse && m.Screen != types.ScreenConnections
}

// syncActiveQueryTab writes the live editor fields back into the snapshot slot.
func (m *Model) syncActiveQueryTab() {
	if m.QueryTabActive < 0 || m.QueryTabActive >= len(m.QueryTabs) {
		if m.editorLive() {
			m.EditorContent = m.EditorArea.Value()
		}
		return
	}
	t := &m.QueryTabs[m.QueryTabActive]
	if m.editorLive() {
		m.EditorContent = m.EditorArea.Value()
		t.Row, t.Col = m.EditorArea.row, m.EditorArea.col
	}
	t.Content = m.EditorContent
	t.SavedName = m.SavedName
	t.SavedBaseline = m.SavedBaseline
}

// loadQueryTab makes tab i active: live fields + a fresh editor area.
func (m *Model) loadQueryTab(i int) {
	t := m.QueryTabs[i]
	m.QueryTabActive = i
	m.EditorContent = t.Content
	m.SavedName = t.SavedName
	m.SavedBaseline = t.SavedBaseline
	m.EditorArea = m.newEditorArea(t.Content)
	m.EditorArea.setCursor(t.Row, t.Col)
	m.EditorArea.Focus()
	m.dismissCompletions()
	m.Focus = types.FocusEditor
}

func (m Model) newQueryTab() (tea.Model, tea.Cmd) {
	m.ensureQueryTabs()
	m.syncActiveQueryTab()
	m.QueryTabs = append(m.QueryTabs, queryTab{Name: "untitled"})
	m.loadQueryTab(len(m.QueryTabs) - 1)
	return m, nil
}

func (m Model) switchQueryTab(delta int) (tea.Model, tea.Cmd) {
	m.ensureQueryTabs()
	if len(m.QueryTabs) <= 1 {
		return m, nil
	}
	m.syncActiveQueryTab()
	n := len(m.QueryTabs)
	m.loadQueryTab(((m.QueryTabActive+delta)%n + n) % n)
	return m, nil
}

// jumpQueryTab activates tab i directly (ctrl+1..9); out-of-range is a no-op.
func (m Model) jumpQueryTab(i int) (tea.Model, tea.Cmd) {
	m.ensureQueryTabs()
	if i < 0 || i >= len(m.QueryTabs) || i == m.QueryTabActive {
		return m, nil
	}
	m.syncActiveQueryTab()
	m.loadQueryTab(i)
	return m, nil
}

func (m Model) closeQueryTab() (tea.Model, tea.Cmd) {
	m.ensureQueryTabs()
	if len(m.QueryTabs) <= 1 {
		return m, nil
	}
	closed := m.QueryTabActive
	m.QueryTabs = append(m.QueryTabs[:closed], m.QueryTabs[closed+1:]...)
	// an in-flight save is pinned by index: keep it on its tab, or drop it with the tab
	switch {
	case m.SavePendingTab == closed:
		m.SavePendingTab = -1
	case m.SavePendingTab > closed:
		m.SavePendingTab--
	}
	if m.QueryTabActive >= len(m.QueryTabs) {
		m.QueryTabActive = len(m.QueryTabs) - 1
	}
	m.loadQueryTab(m.QueryTabActive)
	return m, nil
}

// resetQueryTabs drops all query-buffer state (connect/disconnect boundary).
func (m *Model) resetQueryTabs() {
	m.QueryTabs = nil
	m.QueryTabActive = 0
	m.EditorContent = ""
	m.SavedName = ""
	m.SavedBaseline = ""
	m.EditorArea = sqlEditor{}
	m.QueryRunning = false
	m.SavePendingTab = -1
}

// queryStateSnapshot builds the persistable per-connection state; the active
// tab reads from the live editor mirrors.
func (m Model) queryStateSnapshot() state.State {
	m.ensureQueryTabs()
	m.syncActiveQueryTab()
	var st state.State
	st.SidebarHidden = m.SidebarHidden
	for i, t := range m.QueryTabs {
		st.Tabs = append(st.Tabs, state.Tab{
			Name:      t.Name,
			SQL:       t.Content,
			Active:    i == m.QueryTabActive,
			SavedName: t.SavedName,
			CursorRow: t.Row,
			CursorCol: t.Col,
		})
	}
	return st
}

// autosaveQueryState is the primary persistence trigger, fired on every run
// so anything executed is already on disk.
func (m *Model) autosaveQueryState() tea.Cmd {
	m.ensureQueryTabs()
	m.syncActiveQueryTab()
	return m.Cmds.SaveQueryState(m.connIdent(), m.queryStateSnapshot())
}

// PersistQueryState synchronously writes the query buffers — the disconnect and
// quit backstop (autosave-on-run covers the common path). Never touches the
// file when this session held no buffers at all.
func (m Model) PersistQueryState() {
	if m.CurrentConn == nil {
		return
	}
	if len(m.QueryTabs) == 0 && !m.SidebarHidden &&
		strings.TrimSpace(m.EditorContent) == "" &&
		strings.TrimSpace(m.EditorArea.Value()) == "" {
		return
	}
	_ = state.Save(m.CurrentConn.Name, m.queryStateSnapshot())
}

// openQueryInEditor loads a saved query / history entry into the workspace.
// A clean or blank active buffer is replaced in place; unsaved scratch gets a
// new tab instead so a load never clobbers it (dirty-buffer guard).
func (m Model) openQueryInEditor(content, savedName, baseline string) (tea.Model, tea.Cmd) {
	m.ensureQueryTabs()
	dirty := strings.TrimSpace(m.EditorContent) != "" &&
		m.EditorContent != content &&
		(m.SavedName == "" || m.EditorContent != m.SavedBaseline)
	if dirty {
		m.syncActiveQueryTab()
		m.QueryTabs = append(m.QueryTabs, queryTab{Name: "untitled"})
		m.QueryTabActive = len(m.QueryTabs) - 1
	} else {
		// replaced in place: the slot's name and cursor belonged to the old content
		m.QueryTabs[m.QueryTabActive].Name = "untitled"
		m.QueryTabs[m.QueryTabActive].Row, m.QueryTabs[m.QueryTabActive].Col = 0, 0
		// a save still in flight for the old content would rebind the new one to its name
		if m.SavePendingTab == m.QueryTabActive {
			m.SavePendingTab = -1
		}
	}
	m.EditorContent = content
	m.SavedName = savedName
	m.SavedBaseline = baseline
	mdl, cmd := m.openEditor()
	out := mdl.(Model)
	if dirty {
		out.StatusMsg = "Opened in new tab — unsaved buffer kept"
	}
	return out, cmd
}

// handleQueryStateLoadedMsg restores the persisted buffers on connect. Errors
// and empty state are non-fatal: start blank.
func (m Model) handleQueryStateLoadedMsg(msg types.QueryStateLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.Err != nil || len(msg.State.Tabs) == 0 {
		return m, nil
	}
	if m.Screen == types.ScreenEditor {
		return m, nil // editor already open: don't clobber live buffers
	}
	m.SidebarHidden = msg.State.SidebarHidden
	m.QueryTabs = nil
	active := 0
	for i, t := range msg.State.Tabs {
		if t.Active {
			active = i
		}
		m.QueryTabs = append(m.QueryTabs, queryTab{
			Name:      t.Name,
			Content:   t.SQL,
			SavedName: t.SavedName,
			// restored buffer starts clean against its binding
			SavedBaseline: t.SQL,
			Row:           t.CursorRow,
			Col:           t.CursorCol,
		})
	}
	m.QueryTabActive = active
	t := m.QueryTabs[active]
	m.EditorContent = t.Content
	m.SavedName = t.SavedName
	m.SavedBaseline = t.SavedBaseline
	return m, nil
}

func (m Model) handleQueryStateSavedMsg(msg types.QueryStateSavedMsg) (tea.Model, tea.Cmd) {
	if msg.Err != nil {
		m.StatusMsg = "Query state save failed: " + msg.Err.Error()
	}
	return m, nil
}

// queryTabLabel is the tab's saved-query name when bound (Name and SavedName
// converge after a save), else its display name.
func (m Model) queryTabLabel(i int) string {
	t := m.QueryTabs[i]
	if i == m.QueryTabActive {
		t.SavedName = m.SavedName
	}
	switch {
	case t.SavedName != "":
		return t.SavedName
	case t.Name != "":
		return t.Name
	}
	return "untitled" // pre-naming tabs restored from older state files
}

func (m Model) queryTabBar(width int) string {
	if len(m.QueryTabs) == 0 {
		return ""
	}
	var b strings.Builder
	used := 0
	for i := range m.QueryTabs {
		seg := fmt.Sprintf(" %d:%s ", i+1, truncateRunes(m.queryTabLabel(i), 14))
		w := len([]rune(seg))
		if i > 0 {
			w++ // segment gap
		}
		if used+w > width {
			b.WriteString(dimStyle.Render("…"))
			break
		}
		if i > 0 {
			b.WriteString(" ")
		}
		used += w
		if i == m.QueryTabActive {
			b.WriteString(queryTabActiveStyle.Render(seg))
		} else {
			b.WriteString(queryTabInactiveStyle.Render(seg))
		}
	}
	return b.String()
}
