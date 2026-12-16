package ui

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"

	"github.com/bearded-giant/cellar/internal/tui/types"
)

func TestGridHitTest(t *testing.T) {
	widths := []int{5, 8} // col0 x[0,5), sep, col1 x[8,16)
	// y<4 are chrome (title/rule/header/rule)
	if _, _, ok := gridHitTest(3, 0, widths, 0, 2, 0, 10); ok {
		t.Error("clicks above row 4 should miss (chrome)")
	}
	// first data row (y=4), x in col0
	row, col, ok := gridHitTest(4, 2, widths, 0, 2, 0, 10)
	if !ok || row != 0 || col != 0 {
		t.Errorf("hit = (%d,%d,%v), want row0 col0", row, col, ok)
	}
	// x in col1 (>= 8)
	_, col, ok = gridHitTest(4, 9, widths, 0, 2, 0, 10)
	if !ok || col != 1 {
		t.Errorf("col = %d (ok=%v), want col1", col, ok)
	}
	// y beyond data count -> miss
	if _, _, ok := gridHitTest(20, 0, widths, 0, 2, 0, 3); ok {
		t.Error("click past data rows should miss")
	}
	// dataStart offset applied
	row, _, ok = gridHitTest(4, 0, widths, 0, 2, 50, 10)
	if !ok || row != 50 {
		t.Errorf("row with offset = %d, want 50", row)
	}
}

func TestGridHitTest_MatchesRenderedRows(t *testing.T) {
	m := gridModel() // rows [[1 alpha][2 beta]]
	m.Width, m.Height = 100, 30
	y := -1
	for i, l := range m.renderGridLines(60, 20, true) {
		if strings.Contains(l, "alpha") {
			y = i
			break
		}
	}
	if y < 0 {
		t.Fatal("first data row not rendered")
	}
	widths := colWidths(m.Browse.Columns, m.Browse.Rows, maxCellWidth)
	row, _, ok := gridHitTest(y, 0, widths, 0, len(widths), 0, len(m.Browse.Rows))
	if !ok || row != 0 {
		t.Errorf("a click on the line that draws row 0 (y=%d) hit row %d (ok=%v)", y, row, ok)
	}
}

func TestWideCells_StayInsideThePane(t *testing.T) {
	for _, cursor := range []int{0, 1} {
		m := gridModel()
		m.Width, m.Height = 120, 30 // terminal wider than the 50-col grid pane
		m.Browse.WideCells = true
		m.Browse.ColCursor = cursor
		m.Browse.Rows[0][1] = strings.Repeat("x", 100)
		for _, l := range m.renderGridLines(50, 20, true) {
			if w := lipgloss.Width(l); w > 50 {
				t.Fatalf("cursor on col %d: a %d-cell line in a 50-cell pane", cursor, w)
			}
		}
	}
}

func TestMouseScroll(t *testing.T) {
	m := gridModel()
	m.Focus = types.FocusGrid
	m.Browse.RowCursor = 0
	res, _ := m.mouseScroll(+1)
	if res.(Model).Browse.RowCursor != 1 {
		t.Error("wheel down should advance the grid row cursor")
	}
}
