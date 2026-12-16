package sqlmeta

import "testing"

func TestStatementAt_CursorAfterTheSemicolonThatEndsALine(t *testing.T) {
	cases := []struct {
		name, text string
		off        int
		want       string
	}{
		{"on the semicolon", "select 1;\ndelete from t", 8, "select 1"},
		{"right after it, end of line", "select 1;\ndelete from t", 9, "select 1"},
		{"after trailing spaces", "select 1;  \ndelete from t", 11, "select 1"},
		{"start of the next line", "select 1;\ndelete from t", 10, "delete from t"},
		{"same line, more SQL follows", "select 1; select 2", 9, "select 2"},
		{"end of buffer", "select 1;\nselect 2;", 19, "select 2"},
		{"semicolon inside a string", "select ';\n'; select 2", 9, "select ';\n'"},
	}
	for _, c := range cases {
		if got := StatementAt(c.text, c.off); got != c.want {
			t.Errorf("%s: StatementAt(%q, %d) = %q, want %q", c.name, c.text, c.off, got, c.want)
		}
	}
}
