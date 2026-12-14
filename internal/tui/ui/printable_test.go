package ui

import (
	"strings"
	"testing"
)

func TestGridNeverEmitsControlCharacters(t *testing.T) {
	m := newTestModel()
	m.Browse.Table = "public.t"
	m.Browse.Label = "t"
	m.Browse.Columns = []string{"v"}
	m.Browse.Rows = [][]string{{"a\x1b[2Jb\nc\td\x00e"}}
	m.Browse.Total = 1

	for _, line := range m.renderGridLines(80, 10, true) {
		// lipgloss styling legitimately opens with ESC[; the cell's own ESC[2J must be gone
		if strings.Contains(line, "\x1b[2J") || strings.ContainsAny(line, "\n\t\x00") {
			t.Errorf("control characters reached the terminal: %q", line)
		}
	}
	if got := gridCell("a\x1b[2Jb\nc\td\x00e"); got != "a·[2Jb↵c d·e" {
		t.Errorf("gridCell = %q", got)
	}
}

func TestCellViewKeepsLayoutButNotEscapes(t *testing.T) {
	lines := prettyCellLines("line one\n\tindented \x1b[31mred")
	if len(lines) != 2 || lines[1] != "\tindented ·[31mred" {
		t.Errorf("lines = %q", lines)
	}
}

func TestPrintableLeavesPlainTextAlone(t *testing.T) {
	for _, s := range []string{"", "plain", "naïve ☃ 日本語", "NULL"} {
		if got := printable(s, false); got != s {
			t.Errorf("printable(%q) = %q", s, got)
		}
	}
}
