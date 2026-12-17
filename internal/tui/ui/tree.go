package ui

import (
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/bearded-giant/cellar/internal/tui/types"
)

type nodeKind int

const (
	kindDB nodeKind = iota
	kindGroup
	kindTable
	kindView
	kindFunction
	kindProcedure
)

// the object groups a scope lists after its tables, each under its own node
type treeExtra struct {
	label   string
	kind    nodeKind
	byGroup map[string][]string
}

func (e treeExtra) hasMatch(match func(string) bool) bool {
	return loadedHasMatch(e.byGroup, match)
}

type treeNode struct {
	Key      string // unique expand-state key
	Label    string
	Kind     nodeKind
	Depth    int
	DB       string
	Group    string // schema, for schema drivers
	Table    string // schema-qualified ref for table nodes
	Expanded bool
	HasKids  bool
}

const treeKeySep = "\x1f"

// flattenTree turns the loaded database/table maps into the visible, ordered
// node slice the tree renders and the cursor indexes. Pure — unit tested.
// When TreeFilter is set, only matching nodes (and their ancestors) appear and
// matched ancestors are force-expanded.
func flattenTree(b browseState) []treeNode {
	filter := strings.ToLower(strings.TrimSpace(b.TreeFilter))
	filtering := filter != ""
	match := func(s string) bool { return strings.Contains(strings.ToLower(s), filter) }

	var nodes []treeNode
	for _, db := range b.Databases {
		groups, loaded := b.TablesByDB[db]
		extras := []treeExtra{
			{"views", kindView, b.ViewsByDB[db]},
			{"functions", kindFunction, b.FuncsByDB[db]},
			{"procedures", kindProcedure, b.ProcsByDB[db]},
		}
		extraMatch := func() bool {
			for _, e := range extras {
				if e.hasMatch(match) {
					return true
				}
			}
			return false
		}
		dbMatches := match(db)
		if filtering && !dbMatches && !loadedHasMatch(groups, match) && !extraMatch() {
			continue
		}
		dbExpanded := b.Expanded[db] || (filtering && loaded)
		nodes = append(nodes, treeNode{
			Key: db, Label: db, Kind: kindDB, Depth: 0,
			DB: db, Expanded: dbExpanded, HasKids: true,
		})
		if !dbExpanded || !loaded {
			continue
		}

		if b.UseSchemas {
			keyed := []map[string][]string{groups}
			for _, e := range extras {
				keyed = append(keyed, e.byGroup)
			}
			for _, g := range unionKeys(keyed...) {
				gMatches := match(g)
				childMatch := anyMatch(groups[g], match)
				for _, e := range extras {
					childMatch = childMatch || anyMatch(e.byGroup[g], match)
				}
				if filtering && !dbMatches && !gMatches && !childMatch {
					continue
				}
				gKey := db + treeKeySep + g
				gExpanded := b.Expanded[gKey] || (filtering && (dbMatches || gMatches || childMatch))
				nodes = append(nodes, treeNode{
					Key: gKey, Label: g, Kind: kindGroup, Depth: 1,
					DB: db, Group: g, Expanded: gExpanded, HasKids: true,
				})
				if !gExpanded {
					continue
				}
				for _, t := range sortedCopy(groups[g]) {
					if filtering && !dbMatches && !gMatches && !match(t) {
						continue
					}
					nodes = append(nodes, treeNode{
						Key: gKey + treeKeySep + t, Label: t, Kind: kindTable, Depth: 2,
						DB: db, Group: g, Table: g + "." + t,
					})
				}
				for _, e := range extras {
					nodes = appendExtraNodes(nodes, b, filtering, dbMatches || gMatches, match, gKey, db, g, e, e.byGroup[g], 2)
				}
			}
			continue
		}

		// flat drivers: collapse all groups (usually one) into a table list
		var tables []string
		for _, g := range sortedKeys(groups) {
			tables = append(tables, groups[g]...)
		}
		for _, t := range sortedCopy(tables) {
			if filtering && !dbMatches && !match(t) {
				continue
			}
			nodes = append(nodes, treeNode{
				Key: db + treeKeySep + t, Label: t, Kind: kindTable, Depth: 1,
				DB: db, Table: t,
			})
		}
		for _, e := range extras {
			var flat []string
			for _, g := range sortedKeys(e.byGroup) {
				flat = append(flat, e.byGroup[g]...)
			}
			nodes = appendExtraNodes(nodes, b, filtering, dbMatches, match, db, db, "", e, flat, 1)
		}
	}
	return nodes
}

// appendExtraNodes adds a group node ("views", "functions", "procedures") and
// its children when expanded, after a scope's tables. Absent entirely when the
// scope has none; refs are schema-qualified when group is set (schema drivers),
// bare otherwise. The group key embeds an empty segment so it can never collide
// with a table key.
func appendExtraNodes(nodes []treeNode, b browseState, filtering, ancestorMatch bool, match func(string) bool, parentKey, db, group string, extra treeExtra, names []string, depth int) []treeNode {
	if filtering && !ancestorMatch {
		var keep []string
		for _, v := range names {
			if match(v) {
				keep = append(keep, v)
			}
		}
		names = keep
	}
	if len(names) == 0 {
		return nodes
	}
	key := parentKey + treeKeySep + treeKeySep + extra.label
	expanded := b.Expanded[key] || filtering
	nodes = append(nodes, treeNode{
		Key: key, Label: extra.label, Kind: kindGroup, Depth: depth,
		DB: db, Group: group, Expanded: expanded, HasKids: true,
	})
	if !expanded {
		return nodes
	}
	for _, v := range sortedCopy(names) {
		ref := v
		if group != "" {
			ref = group + "." + v
		}
		nodes = append(nodes, treeNode{
			Key: key + treeKeySep + v, Label: v, Kind: extra.kind, Depth: depth + 1,
			DB: db, Group: group, Table: ref,
		})
	}
	return nodes
}

// unionKeys returns the sorted union of the maps' keys (a schema can hold only
// views or functions, so the schema tier can't iterate tables alone).
func unionKeys(maps ...map[string][]string) []string {
	seen := map[string]bool{}
	var keys []string
	for _, m := range maps {
		for k := range m {
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	sort.Strings(keys)
	return keys
}

func anyMatch(ss []string, match func(string) bool) bool {
	for _, s := range ss {
		if match(s) {
			return true
		}
	}
	return false
}

// loadedHasMatch reports whether any group name or table in the loaded map
// matches (used to decide whether a db should appear under a filter).
func loadedHasMatch(groups map[string][]string, match func(string) bool) bool {
	for g, tables := range groups {
		if match(g) || anyMatch(tables, match) {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string][]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedCopy(ss []string) []string {
	out := append([]string(nil), ss...)
	sort.Strings(out)
	return out
}

// openTable loads a table or view node into the active tab's grid (shared by
// the tree Enter path and "open in new tab").
func (m Model) openTable(node treeNode) (tea.Model, tea.Cmd) {
	m.Browse.TableDB = node.DB
	m.Browse.Table = node.Table
	m.Browse.Label = node.Label
	// the last table's rows must not sit under the new name while it loads: d/o/s would act on them
	m.Browse.Columns, m.Browse.Rows = nil, nil
	m.Browse.Offset = 0
	m.Browse.RowCursor = 0
	m.Browse.PkColumns = nil
	m.Browse.ViewJSON = false
	m.Browse.FKMap = nil
	m.Browse.Crumbs = nil
	m.resetPending()
	m.Browse.IsView = node.Kind == kindView
	m.Browse.GridErr = ""
	m.Focus = types.FocusGrid
	// views have no PK/FK metadata to fetch
	return m, m.loadTableCmd(!m.Browse.IsView)
}

func (m Model) handleBrowseTreeKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	n := len(m.Browse.Nodes)
	switch msg.String() {
	case "/":
		return m.openTreeFilter()
	case "up", "k":
		if m.Browse.Cursor > 0 {
			m.Browse.Cursor--
		}
	case "down", "j":
		if m.Browse.Cursor < n-1 {
			m.Browse.Cursor++
		}
	case "g", "home":
		m.Browse.Cursor = 0
	case "G", "end":
		m.Browse.Cursor = max(n-1, 0)
	case "enter", " ", "space", "right", "l": // v2 delivers space as "space"
		if n == 0 {
			return m, nil
		}
		node := m.Browse.Nodes[m.Browse.Cursor]
		switch node.Kind {
		case kindTable, kindView:
			return m.openTable(node)
		case kindFunction, kindProcedure:
			return m.openRoutineInspector(node)
		case kindDB:
			if m.Browse.Expanded[node.Key] {
				m.Browse.Expanded[node.Key] = false
				m.rebuildTree()
				return m, nil
			}
			m.Browse.Expanded[node.Key] = true
			m.rebuildTree()
			if _, loaded := m.Browse.TablesByDB[node.DB]; !loaded {
				return m, tea.Batch(
					m.Cmds.LoadTables(m.ActiveDriver, node.DB),
					m.Cmds.LoadViews(m.ActiveDriver, node.DB),
					m.Cmds.LoadRoutines(m.ActiveDriver, node.DB),
				)
			}
		case kindGroup:
			m.Browse.Expanded[node.Key] = !m.Browse.Expanded[node.Key]
			m.rebuildTree()
		}
	case "left", "h":
		if n == 0 {
			return m, nil
		}
		node := m.Browse.Nodes[m.Browse.Cursor]
		if node.HasKids && m.Browse.Expanded[node.Key] {
			m.Browse.Expanded[node.Key] = false
			m.rebuildTree()
		}
	case "i":
		if n == 0 {
			return m, nil
		}
		node := m.Browse.Nodes[m.Browse.Cursor]
		switch node.Kind {
		case kindTable, kindView:
			return m.openInspector(node.DB, node.Table, node.Label, node.Kind == kindView)
		case kindFunction, kindProcedure:
			return m.openRoutineInspector(node)
		}
	}
	if m.Browse.Cursor >= len(m.Browse.Nodes) {
		m.Browse.Cursor = max(len(m.Browse.Nodes)-1, 0)
	}
	m.clampTreeTop()
	return m, nil
}

// clampTop keeps a [top, top+height) window valid and covering cursor while
// otherwise leaving top where it is — the sticky scroll the grid's cursor-
// anchored visibleWindow can't give: the list stays put and the cursor roams
// the window until it hits an edge, then the list moves.
func clampTop(top, cursor, total, height int) int {
	if height < 1 {
		height = 1
	}
	if top > cursor {
		top = cursor
	}
	if cursor >= top+height {
		top = cursor - height + 1
	}
	if top > total-height {
		top = total - height
	}
	if top < 0 {
		top = 0
	}
	return top
}

// treeViewportH is the schema tree's visible node-row count in the current
// screen context (editor sidebar vs browse split); the render window and the
// key handler clamp Browse.TreeTop against it so they agree on what's shown.
func (m Model) treeViewportH() int {
	h := m.Height
	if m.Screen != types.ScreenEditor {
		_, _, h = m.browseLayout()
	}
	h-- // schema title line
	if h < 1 {
		h = 1
	}
	return h
}

// clampTreeTop reconciles the sticky scroll offset with the current cursor.
// Call it after any path that moves Browse.Cursor outside rebuildTree — or
// that moves it *after* rebuildTree already clamped against the old cursor —
// else a stale TreeTop makes the list jump on the next keypress.
func (m *Model) clampTreeTop() {
	m.Browse.TreeTop = clampTop(m.Browse.TreeTop, m.Browse.Cursor, len(m.Browse.Nodes), m.treeViewportH())
}

func treeIcon(n treeNode) string {
	switch n.Kind {
	case kindTable:
		return "• "
	case kindView:
		return "◇ "
	case kindFunction, kindProcedure:
		return "ƒ "
	}
	if n.Expanded {
		return "▾ "
	}
	return "▸ "
}

func (m Model) renderTreeLines(width, height int) []string {
	var lines []string
	add := func(plain string, style func(string) string) {
		lines = append(lines, style(padRunes(plain, width)))
	}
	schemaTitle := "Schema"
	if m.Browse.TreeFilter != "" {
		schemaTitle += " /" + m.Browse.TreeFilter
	}
	add(schemaTitle, func(s string) string { return accentStyle.Render(s) })

	if len(m.Browse.Nodes) == 0 {
		add("(loading…)", func(s string) string { return dimStyle.Render(s) })
		return lines
	}

	bodyH := height - 1
	if bodyH < 1 {
		bodyH = 1
	}
	total := len(m.Browse.Nodes)
	start := clampTop(m.Browse.TreeTop, m.Browse.Cursor, total, bodyH)
	end := min(start+bodyH, total)
	for i := start; i < end; i++ {
		node := m.Browse.Nodes[i]
		txt := "  " + strings.Repeat("  ", node.Depth) + treeIcon(node) + node.Label
		switch {
		case i == m.Browse.Cursor && m.Focus == types.FocusTree:
			lines = append(lines, selectedRowStyle.Render(padRunes(txt, width)))
		case i == m.Browse.Cursor:
			lines = append(lines, accentStyle.Render(padRunes(txt, width)))
		default:
			lines = append(lines, normalStyle.Render(padRunes(txt, width)))
		}
	}
	return lines
}
