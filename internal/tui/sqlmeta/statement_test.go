package sqlmeta

import (
	"reflect"
	"testing"
)

func TestSplitStatements(t *testing.T) {
	cases := []struct {
		name string
		text string
		want []string
	}{
		{"single", "select 1", []string{"select 1"}},
		{"multi with blanks trimmed", "select 1;\n\nselect 2;\n", []string{"select 1", "select 2"}},
		{"semicolon in string is not a split", "select ';' ; select 2", []string{"select ';'", "select 2"}},
		{"empty", "   \n ", nil},
		{
			"dollar-quoted body is one statement",
			"create function f() returns void as $$ begin perform 1; delete from users; end; $$ language plpgsql; select 2;",
			[]string{"create function f() returns void as $$ begin perform 1; delete from users; end; $$ language plpgsql", "select 2"},
		},
		{
			"tagged dollar quote",
			"do $body$ begin raise notice 'x'; end $body$; select 1",
			[]string{"do $body$ begin raise notice 'x'; end $body$", "select 1"},
		},
		{"inner tag does not close an outer one", "select $a$ x $b$ ; $a$; select 1", []string{"select $a$ x $b$ ; $a$", "select 1"}},
		{"positional params are not dollar quotes", "select $1; select $2", []string{"select $1", "select $2"}},
		{"dollar inside an identifier is not an opener", "select a$b$c; select 2", []string{"select a$b$c", "select 2"}},
		{"escape string keeps its backslash quote", `select E'it\'s; ok'; select 2`, []string{`select E'it\'s; ok'`, "select 2"}},
		{"plain string ending in a backslash", `select 'C:\'; select 2`, []string{`select 'C:\'`, "select 2"}},
		{"nested block comment", "/* a /* b */ delete from t; */ select 1", []string{"/* a /* b */ delete from t; */ select 1"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := SplitStatements(c.text); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("SplitStatements(%q) = %#v, want %#v", c.text, got, c.want)
			}
		})
	}
}

func TestStatementBoundsAt(t *testing.T) {
	text := "select 1;\nselect 2;\nselect 3"
	// cursor in the middle statement ("select 2", starts at offset 10)
	start, end := StatementBoundsAt(text, 13)
	if got := text[start:end]; got != "\nselect 2" {
		t.Fatalf("middle bounds = %q, want '\\nselect 2'", got)
	}
	// cursor on a ';' selects the statement it closes
	start, end = StatementBoundsAt(text, 8)
	if got := text[start:end]; got != "select 1" {
		t.Fatalf("on-semicolon bounds = %q, want 'select 1'", got)
	}
}

func TestStatementAt(t *testing.T) {
	cases := []struct {
		name string
		text string
		off  int
		want string
	}{
		{"no separator returns whole text", "select * from users", 3, "select * from users"},
		{"cursor in first statement", "select 1;\nselect 2", 2, "select 1"},
		{"cursor in second statement", "select 1;\nselect 2", 12, "select 2"},
		{"semicolon inside string is not a boundary", "select ';' as x, 2", 15, "select ';' as x, 2"},
		{"semicolon inside line comment is not a boundary", "select 1 -- a; b\nfrom t", 20, "select 1 -- a; b\nfrom t"},
		{"cursor on the semicolon runs the closing statement", "select 1;select 2", 8, "select 1"},
		{
			"cursor inside a dollar-quoted body runs the whole statement",
			"do $$ begin delete from users; end $$; select 2", 20,
			"do $$ begin delete from users; end $$",
		},
		{"cursor in trailing space after final semicolon walks back", "select 1;  ", 11, "select 1"},
		{"empty buffer", "", 0, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := StatementAt(c.text, c.off); got != c.want {
				t.Fatalf("StatementAt(%q, %d) = %q, want %q", c.text, c.off, got, c.want)
			}
		})
	}
}
