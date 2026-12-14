package drivers

import (
	"errors"
	"regexp"
	"strings"
)

// blocked wherever they appear: these can hide inside a CTE or behind EXPLAIN
var readOnlyBlockedKeywords = []string{
	"INSERT", "UPDATE", "DELETE", "DROP", "ALTER",
	"TRUNCATE", "MERGE",
	"GRANT", "REVOKE", "RENAME",
	"CREATE", "INTO",
	"SETVAL", "NEXTVAL",
	// would lift the server-side read-only default the driver sets
	"READ WRITE", "DEFAULT_TRANSACTION_READ_ONLY", "TRANSACTION_READ_ONLY", "SET_CONFIG",
}

// blocked only as the statement's verb: as bare words they are also ordinary
// column names (load, lock, copy) or functions (replace)
var readOnlyBlockedVerbs = []string{
	"REPLACE", "DO", "CALL", "COPY", "VACUUM", "REINDEX", "CLUSTER", "REFRESH",
	"COMMENT", "LOCK", "LOAD", "IMPORT", "REASSIGN", "SECURITY LABEL",
	"RESET ALL", "DISCARD",
}

// allowed as the statement's opening words even though they contain a blocked keyword
var readOnlyAllowedKeywords = []string{
	"CREATE TEMPORARY TABLE", "CREATE TEMP TABLE",
	"CREATE TEMP VIEW", "CREATE TEMPORARY VIEW",
	"SHOW",
}

var (
	sqlLineComment  = regexp.MustCompile(`--[^\n]*`)
	sqlBlockComment = regexp.MustCompile(`/\*[\s\S]*?\*/`)
	// literals and quoted identifiers are blanked so their contents can't trip
	// (or hide from) the keyword scan
	sqlEscapeString = regexp.MustCompile(`\bE'(?:[^'\\]|\\[\s\S]|'')*'`)
	sqlSingleQuoted = regexp.MustCompile(`'(?:[^']|'')*'`)
	sqlDoubleQuoted = regexp.MustCompile(`"(?:[^"]|"")*"`)
	sqlBacktickID   = regexp.MustCompile("`(?:[^`]|``)*`")

	readOnlyBlockedPattern = keywordPattern(``, readOnlyBlockedKeywords)
	readOnlyVerbPattern    = keywordPattern(`^`, readOnlyBlockedVerbs)
	readOnlyAllowedPattern = keywordPattern(`^`, readOnlyAllowedKeywords)
)

// keywordPattern matches any of the (upper-case) keywords on word boundaries,
// with flexible whitespace between the words of a multi-word keyword.
func keywordPattern(anchor string, keywords []string) *regexp.Regexp {
	alternatives := make([]string, len(keywords))
	for i, k := range keywords {
		alternatives[i] = strings.ReplaceAll(regexp.QuoteMeta(k), ` `, `\s+`)
	}
	return regexp.MustCompile(anchor + `\b(?:` + strings.Join(alternatives, `|`) + `)\b`)
}

// IsQueryMutation checks if a SQL query is a mutation operation. Blocked
// keywords are matched anywhere in the statement (word-bounded, outside
// strings/comments) — a prefix check alone misses WITH-wrapped DML like
// "WITH d AS (DELETE ...) SELECT ..." and "EXPLAIN ANALYZE DELETE ...",
// which drivers execute for real.
//
// This is a guard against accidents, not a security boundary: a function call
// can still write. Postgres connections add default_transaction_read_only on
// the server; a read-only role is what actually stops a determined user.
func IsQueryMutation(query string) bool {
	upperQuery := strings.TrimSpace(strings.ToUpper(query))
	upperQuery = sqlLineComment.ReplaceAllString(upperQuery, "")
	upperQuery = sqlBlockComment.ReplaceAllString(upperQuery, "")
	// E'' first: its backslash-escaped quote would end a plain literal early
	// and leave the rest of the statement looking like string contents
	upperQuery = sqlEscapeString.ReplaceAllString(upperQuery, "''")
	upperQuery = sqlSingleQuoted.ReplaceAllString(upperQuery, "''")
	upperQuery = sqlDoubleQuoted.ReplaceAllString(upperQuery, `""`)
	upperQuery = sqlBacktickID.ReplaceAllString(upperQuery, "``")
	upperQuery = strings.TrimSpace(upperQuery)

	if readOnlyAllowedPattern.MatchString(upperQuery) {
		return false
	}
	return readOnlyVerbPattern.MatchString(upperQuery) || readOnlyBlockedPattern.MatchString(upperQuery)
}

func ValidateQueryForReadOnly(query string) error {
	if IsQueryMutation(query) {
		return errors.New("mutation queries are not allowed in read-only mode")
	}
	return nil
}
