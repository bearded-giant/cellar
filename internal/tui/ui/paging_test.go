package ui

import (
	"strings"
	"testing"
)

func TestHasNextPage(t *testing.T) {
	page := make([][]string, 100)
	cases := []struct {
		name string
		b    browseState
		want bool
	}{
		{"exact total with rows left", browseState{Rows: page, Limit: 100, Offset: 0, Total: 250}, true},
		{"exact total on the last page", browseState{Rows: page[:50], Limit: 100, Offset: 200, Total: 250}, false},
		{"estimate that ran low still pages while pages are full", browseState{Rows: page, Limit: 100, Offset: 900, Total: 950, TotalApprox: true}, true},
		{"estimate stops on a short page", browseState{Rows: page[:10], Limit: 100, Offset: 900, Total: 5000, TotalApprox: true}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := (Model{Browse: c.b}).hasNextPage(); got != c.want {
				t.Errorf("hasNextPage = %v, want %v", got, c.want)
			}
		})
	}
}

func TestGridFooterMarksEstimatedTotal(t *testing.T) {
	m := newTestModel()
	m.Browse.Table = "public.big"
	m.Browse.Label = "big"
	m.Browse.Columns = []string{"id"}
	m.Browse.Rows = [][]string{{"1"}}
	m.Browse.Total = 5000000
	m.Browse.TotalApprox = true
	if got := strings.Join(m.renderGridLines(80, 10, true), "\n"); !strings.Contains(got, "of ~5000000") {
		t.Errorf("an estimated total must be marked, got:\n%s", got)
	}
	m.Browse.TotalApprox = false
	if got := strings.Join(m.renderGridLines(80, 10, true), "\n"); !strings.Contains(got, "of 5000000") || strings.Contains(got, "~") {
		t.Errorf("an exact total must not be marked, got:\n%s", got)
	}
}
