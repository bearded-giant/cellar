package ui

import (
	"strings"
	"testing"

	"github.com/bearded-giant/cellar/drivers"
	"github.com/bearded-giant/cellar/internal/tui/types"
)

func gridModel() Model {
	m := browseModel()
	m.Browse.Table = "widgets"
	m.Browse.TableDB = "app"
	m.Browse.Label = "widgets"
	m.Browse.Columns = []string{"id", "name"}
	m.Browse.Rows = [][]string{{"1", "alpha"}, {"2", "beta"}}
	m.Browse.PkColumns = []string{"id"}
	m.ActiveDriver = &drivers.SQLite{}
	m.Focus = types.FocusGrid
	return m
}

func TestGenerateDelete_UsesPK(t *testing.T) {
	m := gridModel()
	m.Browse.RowCursor = 0

	res, _ := m.generateDelete()
	m = res.(Model)
	if m.Screen != types.ScreenEditor {
		t.Fatalf("generateDelete should open the editor, screen=%v", m.Screen)
	}
	sql := m.EditorContent
	if !strings.Contains(sql, "DELETE FROM `widgets`") {
		t.Errorf("missing DELETE target:\n%s", sql)
	}
	if !strings.Contains(sql, "`id` = ") || !strings.Contains(sql, "1") {
		t.Errorf("WHERE should target the pk id=1:\n%s", sql)
	}
	if strings.Contains(sql, "`name` = ") {
		t.Errorf("PK delete must not include non-pk columns:\n%s", sql)
	}
}

func TestGenerateDelete_NoPKUsesAllColumns(t *testing.T) {
	m := gridModel()
	m.Browse.PkColumns = nil // no PK -> WHERE every column
	m.Browse.RowCursor = 0

	res, _ := m.generateDelete()
	sql := res.(Model).EditorContent
	if !strings.Contains(sql, "`id` = ") || !strings.Contains(sql, "`name` = ") {
		t.Errorf("no-PK delete should constrain on all columns:\n%s", sql)
	}
	if !strings.Contains(sql, " AND ") {
		t.Errorf("no-PK delete should AND the column predicates:\n%s", sql)
	}
}

func TestGenerateDelete_NullCellUsesIsNull(t *testing.T) {
	m := gridModel()
	m.Browse.PkColumns = nil
	m.Browse.Rows = [][]string{{"1", "NULL&"}} // name is SQL NULL
	m.Browse.RowCursor = 0

	res, _ := m.generateDelete()
	sql := res.(Model).EditorContent
	if !strings.Contains(sql, "`name` IS NULL") {
		t.Errorf("NULL cell should produce IS NULL, not = 'NULL':\n%s", sql)
	}
}

func TestGenerateInsert_Template(t *testing.T) {
	m := gridModel()
	res, _ := m.generateInsert()
	m = res.(Model)
	if m.Screen != types.ScreenEditor {
		t.Fatalf("generateInsert should open the editor, screen=%v", m.Screen)
	}
	sql := m.EditorContent
	if !strings.Contains(sql, "INSERT INTO `widgets` (`id`, `name`)") {
		t.Errorf("missing INSERT column list:\n%s", sql)
	}
	if !strings.Contains(sql, "<id>") || !strings.Contains(sql, "<name>") {
		t.Errorf("VALUES should be column placeholders:\n%s", sql)
	}
}

func TestAppendToEditor_KeepsExistingContent(t *testing.T) {
	m := gridModel()
	m.EditorContent = "SELECT 1;"
	m.Browse.RowCursor = 0

	res, _ := m.generateDelete()
	sql := res.(Model).EditorContent
	if !strings.HasPrefix(sql, "SELECT 1;") {
		t.Errorf("existing editor content should be preserved:\n%s", sql)
	}
	if !strings.Contains(sql, "DELETE FROM `widgets`") {
		t.Errorf("new statement should be appended:\n%s", sql)
	}
}

func postgresGridModel() Model {
	m := gridModel()
	m.ActiveDriver = &drivers.Postgres{}
	m.Browse.UseSchemas = true
	m.Browse.Table = "public.Order"
	m.Browse.Columns = []string{"userId", "order"}
	m.Browse.Rows = [][]string{{"1", "a"}}
	m.Browse.PkColumns = []string{"userId"}
	return m
}

func TestGeneratedSQL_QuotesPostgresIdentifiers(t *testing.T) {
	m := postgresGridModel()

	res, _ := m.generateDelete()
	if got, want := res.(Model).EditorContent, `DELETE FROM "public"."Order"`+"\n"+`WHERE "userId" = '1';`; got != want {
		t.Errorf("delete =\n%s\nwant\n%s", got, want)
	}

	res, _ = m.generateInsert()
	if got, want := res.(Model).EditorContent, `INSERT INTO "public"."Order" ("userId", "order")`+"\n"+`VALUES (<userId>, <order>);`; got != want {
		t.Errorf("insert =\n%s\nwant\n%s", got, want)
	}

	m.Browse.ColCursor = 1
	res, _ = m.cycleSort()
	if got := res.(Model).Browse.Sort; got != `"order" ASC` {
		t.Errorf("sort = %q, a reserved-word column must be quoted", got)
	}
}

func TestGenerateDelete_RefusesWhenAKeyColumnIsMissing(t *testing.T) {
	m := postgresGridModel()
	m.Browse.PkColumns = []string{"userId", "tenant"} // tenant is not in the loaded columns

	res, _ := m.generateDelete()
	m = res.(Model)
	if m.EditorContent != "" || m.Screen == types.ScreenEditor {
		t.Errorf("a DELETE missing a key column would match extra rows, got:\n%s", m.EditorContent)
	}
	if !strings.Contains(m.StatusMsg, "tenant") {
		t.Errorf("StatusMsg = %q, want it to name the missing column", m.StatusMsg)
	}
}

func TestCycleSort_CursorPastColumnsIsANoOp(t *testing.T) {
	m := gridModel()
	m.Browse.ColCursor = 5
	res, cmd := m.cycleSort()
	if cmd != nil || res.(Model).Browse.Sort != "" {
		t.Error("sorting with the cursor past the column set must do nothing")
	}
}

func TestChangingTable_DropsThePreviousTablesRows(t *testing.T) {
	m := gridModel()
	res, _ := m.openTable(treeNode{DB: "app", Table: "other", Label: "other", Kind: kindTable})
	m = res.(Model)
	if len(m.Browse.Rows) != 0 || len(m.Browse.Columns) != 0 {
		t.Fatalf("rows of widgets still sit under %q: %v", m.Browse.Table, m.Browse.Rows)
	}
	res, _ = m.generateDelete()
	if got := res.(Model).EditorContent; got != "" {
		t.Errorf("a DELETE was built from another table's row: %q", got)
	}

	m = gridModel()
	res, _ = m.navigateTable("app", "owners", "owners", "", "", 0)
	if n := len(res.(Model).Browse.Rows); n != 0 {
		t.Errorf("an FK jump kept %d rows of the table it left", n)
	}
}
