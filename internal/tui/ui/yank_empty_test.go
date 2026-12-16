package ui

import (
	"testing"

	"github.com/bearded-giant/cellar/internal/tui/types"
)

func TestOpenYank_NothingToCopyFromAnEmptyResult(t *testing.T) {
	m := gridModel()
	m.Browse.Rows = nil
	res, _ := m.openYank()
	if got := res.(Model); got.Screen == types.ScreenYank || got.StatusMsg != "Nothing to copy" {
		t.Errorf("screen=%v status=%q: a zero-row result offered a row to copy", got.Screen, got.StatusMsg)
	}
}
