package drivers

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/xo/dburl"

	"github.com/bearded-giant/cellar/models"
)

// register the mysql driver with database/sql and silence its internal logger
// (stray stderr writes corrupt the alt-screen TUI).
func init() {
	_ = mysqldriver.SetLogger(log.New(io.Discard, "", 0))
}

type MySQL struct {
	Connection *sql.DB
	Provider   string

	readOnly bool
	// set once by the first connection the server refused read-only mode on; read by the UI after Connect
	readOnlyErr atomic.Pointer[error]

	// the editor's own connection: a transaction, SET and temp tables hold across runs, and the statements of
	// one transaction cannot land on different pool connections
	mu          sync.Mutex
	session     *sql.Conn
	sessionUsed time.Time
	// read off the statements the session ran: the driver does not expose the server's in-transaction flag.
	// read by the UI on every render, so they must not wait on mu
	inTx          atomic.Bool
	autocommitOff atomic.Bool
}

const mysqlSessionIdleCheck = 5 * time.Second

func (db *MySQL) sessionConn(ctx context.Context) (*sql.Conn, error) {
	db.mu.Lock()
	defer db.mu.Unlock()

	if db.session != nil && time.Since(db.sessionUsed) > mysqlSessionIdleCheck {
		// its own deadline: a canceled statement must not make a live session look dead
		pingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mysqlSessionIdleCheck)
		err := db.session.PingContext(pingCtx)
		cancel()
		if err != nil && db.dropSessionLocked() {
			return nil, ErrTransactionLost
		}
	}
	if db.session == nil {
		conn, err := db.Connection.Conn(ctx)
		if err != nil {
			return nil, err
		}
		db.session = conn
	}
	db.sessionUsed = time.Now()
	return db.session, nil
}

func (db *MySQL) dropSessionLocked() (lostTransaction bool) {
	lostTransaction = db.TxStatus() != ""
	db.inTx.Store(false)
	db.autocommitOff.Store(false)
	if db.session != nil {
		_ = db.session.Close()
	}
	db.session = nil
	return lostTransaction
}

// a session found dead is reopened; if a transaction went with it the statement is refused, never run in autocommit
func (db *MySQL) withSession(ctx context.Context, query string, fn func(*sql.Conn) error) error {
	for attempt := 0; ; attempt++ {
		conn, err := db.sessionConn(ctx)
		if err != nil {
			return err
		}
		err = fn(conn)
		// ErrInvalidConn: the socket died and the statement may have been sent, so it is not retried
		invalid := errors.Is(err, mysqldriver.ErrInvalidConn)
		if invalid || errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) {
			db.mu.Lock()
			lost := db.dropSessionLocked()
			db.mu.Unlock()
			if lost {
				return ErrTransactionLost
			}
			if attempt == 0 && !invalid {
				continue
			}
			return err
		}
		if err == nil {
			db.noteStatement(query)
		}
		return err
	}
}

var mysqlAutocommitOff = regexp.MustCompile(`AUTOCOMMIT\s*=\s*(0|OFF|FALSE)\b`)

// a wrong guess must lean towards "open": then a lost connection is reported instead of quietly reopened.
// so nothing here guesses at implicit commits (DDL), which would close a transaction that may still be open
func (db *MySQL) noteStatement(query string) {
	q := strings.ToUpper(query)
	q = sqlBlockComment.ReplaceAllString(sqlLineComment.ReplaceAllString(q, ""), "")
	words := strings.Fields(strings.TrimRight(strings.TrimSpace(q), ";"))
	if len(words) == 0 {
		return
	}
	second := ""
	if len(words) > 1 {
		second = words[1]
	}
	switch {
	case words[0] == "BEGIN", words[0] == "START" && second == "TRANSACTION":
		db.inTx.Store(true)
	case words[0] == "COMMIT", words[0] == "ROLLBACK" && second != "TO":
		db.inTx.Store(strings.Contains(q, "AND CHAIN"))
	case words[0] == "SET" && strings.Contains(q, "AUTOCOMMIT"):
		// off: every statement from here on opens a transaction
		db.autocommitOff.Store(mysqlAutocommitOff.MatchString(q))
	}
}

func (db *MySQL) TxStatus() string {
	if db.inTx.Load() || db.autocommitOff.Load() {
		return "open"
	}
	return ""
}

// must be called before Connect
func (db *MySQL) SetReadOnly(readOnly bool) {
	db.readOnly = readOnly
}

// why the server is not enforcing read-only, nil when it is or was not asked to
func (db *MySQL) ReadOnlyErr() error {
	if err := db.readOnlyErr.Load(); err != nil {
		return *err
	}
	return nil
}

// every connection of a read-only pool starts its transactions read only, so the server refuses a write the
// statement scan cannot see (a function that inserts)
type mysqlReadOnlyConnector struct {
	driver.Connector
	db *MySQL
}

func (c mysqlReadOnlyConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	execer, ok := conn.(driver.ExecerContext)
	if !ok {
		return conn, nil
	}
	if _, err := execer.ExecContext(ctx, "SET SESSION TRANSACTION READ ONLY", nil); err != nil {
		// a proxy that does not know the statement answers with an error and the connection lives on:
		// keep it, the scan still guards. anything else is a broken connection
		var refused *mysqldriver.MySQLError
		if !errors.As(err, &refused) {
			_ = conn.Close()
			return nil, err
		}
		c.db.readOnlyErr.CompareAndSwap(nil, &err)
	}
	return conn, nil
}

func (db *MySQL) open(urlstr string) (*sql.DB, error) {
	if !db.readOnly {
		return dburl.Open(urlstr)
	}
	u, err := dburl.Parse(urlstr)
	if err != nil {
		return nil, err
	}
	if u.Driver != "mysql" {
		return dburl.Open(urlstr)
	}
	cfg, err := mysqldriver.ParseDSN(u.DSN)
	if err != nil {
		return nil, err
	}
	connector, err := mysqldriver.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(mysqlReadOnlyConnector{Connector: connector, db: db}), nil
}

func (db *MySQL) TestConnection(urlstr string) (err error) {
	return db.Connect(urlstr)
}

// the driver's own default waits on the os, which can be minutes
const mysqlDialTimeout = "10s"

func withDefaultParam(urlstr, key, value string) string {
	u, err := url.Parse(urlstr)
	if err != nil || u.Scheme == "" {
		return urlstr
	}
	q := u.Query()
	if q.Has(key) {
		return urlstr
	}
	q.Set(key, value)
	u.RawQuery = q.Encode()
	return u.String()
}

func (db *MySQL) Connect(urlstr string) (err error) {
	db.SetProvider(DriverMySQL)

	conn, err := db.open(withDefaultParam(urlstr, "timeout", mysqlDialTimeout))
	if err != nil {
		return err
	}

	if err := conn.Ping(); err != nil {
		_ = conn.Close()
		return err
	}

	db.Connection = conn
	return nil
}

func (db *MySQL) Close() error {
	if db.Connection == nil {
		return nil
	}
	db.mu.Lock()
	db.dropSessionLocked()
	db.mu.Unlock()
	return db.Connection.Close()
}

func (db *MySQL) GetDatabases() ([]string, error) {
	var databases []string

	rows, err := db.Connection.Query("SHOW DATABASES")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var database string
		err := rows.Scan(&database)
		if err != nil {
			return nil, err
		}
		if database != "information_schema" && database != "mysql" && database != "performance_schema" && database != "sys" {
			databases = append(databases, database)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return databases, nil
}

func (db *MySQL) GetTables(database string) (map[string][]string, error) {
	if database == "" {
		return nil, errors.New("database name is required")
	}

	rows, err := db.Connection.Query(fmt.Sprintf("SHOW FULL TABLES FROM %s WHERE Table_type = 'BASE TABLE'", myQuoteIdent(database)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tables := make(map[string][]string)
	for rows.Next() {
		var table, tableType string
		err = rows.Scan(&table, &tableType)
		if err != nil {
			return nil, err
		}

		tables[database] = append(tables[database], table)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return tables, nil
}

func (db *MySQL) GetTableColumns(database, table string) (results [][]string, err error) {
	if database == "" {
		return nil, errors.New("database name is required")
	}

	if table == "" {
		return nil, errors.New("table name is required")
	}

	query := "SHOW FULL COLUMNS FROM "
	// #nosec G202 -- the identifiers are quoted by formatTableName
	query += db.formatTableName(database, table)

	rows, err := db.Connection.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	results = append(results, columns)

	for rows.Next() {
		rowValues := make([]any, len(columns))

		for i := range columns {
			rowValues[i] = new(sql.RawBytes)
		}

		err = rows.Scan(rowValues...)
		if err != nil {
			return nil, err
		}

		var row []string
		for _, col := range rowValues {
			row = append(row, string(*col.(*sql.RawBytes)))
		}

		results = append(results, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return results, nil
}

func (db *MySQL) GetConstraints(database, table string) (results [][]string, err error) {
	if database == "" {
		return nil, errors.New("database name is required")
	}

	if table == "" {
		return nil, errors.New("table name is required")
	}

	query := "SELECT CONSTRAINT_NAME, COLUMN_NAME, REFERENCED_TABLE_NAME, REFERENCED_COLUMN_NAME FROM information_schema.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?"

	rows, err := db.Connection.Query(query, database, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	results = append(results, columns)

	for rows.Next() {
		rowValues := make([]any, len(columns))
		for i := range columns {
			rowValues[i] = new(sql.RawBytes)
		}

		err = rows.Scan(rowValues...)
		if err != nil {
			return nil, err
		}

		var row []string
		for _, col := range rowValues {
			row = append(row, string(*col.(*sql.RawBytes)))
		}

		results = append(results, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return results, nil
}

func (db *MySQL) GetForeignKeys(database, table string) (results [][]string, err error) {
	if database == "" {
		return nil, errors.New("database name is required")
	}

	if table == "" {
		return nil, errors.New("table name is required")
	}

	query := "SELECT TABLE_NAME, COLUMN_NAME, CONSTRAINT_NAME, REFERENCED_COLUMN_NAME, REFERENCED_TABLE_NAME FROM information_schema.KEY_COLUMN_USAGE WHERE REFERENCED_TABLE_SCHEMA = ? AND REFERENCED_TABLE_NAME = ?"

	rows, err := db.Connection.Query(query, database, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	results = append(results, columns)

	for rows.Next() {
		rowValues := make([]any, len(columns))
		for i := range columns {
			rowValues[i] = new(sql.RawBytes)
		}

		err = rows.Scan(rowValues...)
		if err != nil {
			return nil, err
		}

		var row []string
		for _, col := range rowValues {
			row = append(row, string(*col.(*sql.RawBytes)))
		}

		results = append(results, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return results, nil
}

func (db *MySQL) GetIndexes(database, table string) (results [][]string, err error) {
	if database == "" {
		return nil, errors.New("database name is required")
	}

	if table == "" {
		return nil, errors.New("table name is required")
	}

	query := "SHOW INDEX FROM "
	// #nosec G202 -- the identifiers are quoted by formatTableName
	query += db.formatTableName(database, table)

	rows, err := db.Connection.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	results = append(results, columns)

	for rows.Next() {
		rowValues := make([]any, len(columns))
		for i := range columns {
			rowValues[i] = new(sql.RawBytes)
		}

		err = rows.Scan(rowValues...)
		if err != nil {
			return nil, err
		}

		var row []string
		for _, col := range rowValues {
			row = append(row, string(*col.(*sql.RawBytes)))
		}

		results = append(results, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return results, nil
}

func (db *MySQL) GetRecords(ctx context.Context, database, table, where, sort string, offset, limit int) (paginatedResults [][]string, totalRecords int, queryString string, err error) {
	if table == "" {
		return nil, 0, "", errors.New("table name is required")
	}

	if database == "" {
		return nil, 0, "", errors.New("database name is required")
	}

	if limit == 0 {
		limit = DefaultRowLimit
	}

	queryString = "SELECT * FROM "
	queryString += db.formatTableName(database, table)

	if where != "" {
		queryString += fmt.Sprintf(" %s", where)
	}

	if sort != "" {
		queryString += fmt.Sprintf(" ORDER BY %s", sort)
	}

	queryString += " LIMIT ?, ?"

	paginatedRows, err := db.Connection.QueryContext(ctx, queryString, offset, limit)
	if err != nil {
		return nil, 0, queryString, err
	}
	defer paginatedRows.Close()

	columns, err := paginatedRows.Columns()
	if err != nil {
		return nil, 0, queryString, err
	}

	paginatedResults = append(paginatedResults, columns)

	for paginatedRows.Next() {
		nullStringSlice := make([]sql.NullString, len(columns))

		rowValues := make([]any, len(columns))
		for i := range nullStringSlice {
			rowValues[i] = &nullStringSlice[i]
		}

		err = paginatedRows.Scan(rowValues...)
		if err != nil {
			return nil, 0, queryString, err
		}

		var row []string
		for _, col := range nullStringSlice {
			if col.Valid {
				if col.String == "" {
					row = append(row, "EMPTY&")
				} else {
					row = append(row, col.String)
				}
			} else {
				row = append(row, "NULL&")
			}
		}

		paginatedResults = append(paginatedResults, row)
	}
	if err := paginatedRows.Err(); err != nil {
		return nil, 0, queryString, err
	}
	// close to release the connection
	if err := paginatedRows.Close(); err != nil {
		return nil, 0, queryString, err
	}

	countQuery := "SELECT COUNT(*) FROM "
	countQuery += fmt.Sprintf("`%s`.", database)
	countQuery += fmt.Sprintf("`%s`", table)
	if where != "" { // Add WHERE clause to count query as well if it exists
		// #nosec G202 -- the filter is the user's own WHERE clause, typed in the grid
		countQuery += fmt.Sprintf(" %s", where)
	}
	countRow := db.Connection.QueryRowContext(ctx, countQuery)
	if err := countRow.Scan(&totalRecords); err != nil {
		// Return the main query string even if count fails, for debugging.
		return paginatedResults, 0, queryString, err
	}

	// Replace the limit and offset with actual values in the query string
	queryString = strings.Replace(queryString, "?", strconv.Itoa(offset), 1)
	queryString = strings.Replace(queryString, "?", strconv.Itoa(limit), 1)

	return paginatedResults, totalRecords, queryString, nil
}

func (db *MySQL) ExecuteQuery(ctx context.Context, query string, limit int) (results [][]string, total int, err error) {
	err = db.withSession(ctx, query, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()

		columns, err := rows.Columns()
		if err != nil {
			return err
		}

		records := make([][]string, 0)
		for rows.Next() {
			row, err := scanCells(rows, len(columns))
			if err != nil {
				return err
			}

			records = append(records, row)
			if limit > 0 && len(records) > limit {
				break
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// Prepend the columns to the records.
		results = append([][]string{columns}, records...)
		total = len(records)
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return results, total, nil
}

func (db *MySQL) ExecuteDMLStatement(ctx context.Context, query string) (result string, err error) {
	err = db.withSession(ctx, query, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, query)
		if err != nil {
			return err
		}
		rowsAffected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		result = fmt.Sprintf("%d rows affected", rowsAffected)
		return nil
	})
	return result, err
}

func (db *MySQL) GetPrimaryKeyColumnNames(database, table string) (primaryKeyColumnName []string, err error) {
	if database == "" {
		return nil, errors.New("database name is required")
	}

	if table == "" {
		return nil, errors.New("table name is required")
	}

	rows, err := db.Connection.Query("SELECT column_name FROM information_schema.key_column_usage WHERE table_schema = ? AND table_name = ? AND constraint_name = ?", database, table, "PRIMARY")
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	for rows.Next() {
		var colName string
		err = rows.Scan(&colName)
		if err != nil {
			return nil, err
		}

		if rows.Err() != nil {
			return nil, rows.Err()
		}

		primaryKeyColumnName = append(primaryKeyColumnName, colName)
	}

	if rows.Err() != nil {
		return nil, rows.Err()
	}

	return primaryKeyColumnName, nil
}

func (db *MySQL) SetProvider(provider string) {
	db.Provider = provider
}

func (db *MySQL) GetProvider() string {
	return db.Provider
}

// myQuoteIdent doubles embedded backticks so enumerated names cannot break
// the interpolated SHOW/SELECT statements they land in.
func myQuoteIdent(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

func (db *MySQL) formatTableName(database, table string) string {
	return myQuoteIdent(database) + "." + myQuoteIdent(table)
}

func (db *MySQL) FormatArg(arg any, colType models.CellValueType) any {
	if colType == models.Null {
		return sql.NullString{
			String: "",
			Valid:  false,
		}
	}

	if colType == models.Default {
		return fmt.Sprintf("%v", arg)
	}

	if colType == models.Empty {
		return ""
	}

	if colType == models.String {
		switch v := arg.(type) {
		case int, int64:
			return fmt.Sprintf("%d", v)
		case float64, float32:
			s := fmt.Sprintf("%f", v)
			s = strings.TrimRight(s, "0")
			if strings.HasSuffix(s, ".") {
				s += "0"
			}
			return s
		case string:
			return v
		case []byte:
			return "'" + string(v) + "'"
		default:
			return fmt.Sprintf("%v", v)
		}
	}

	return fmt.Sprintf("%v", arg)
}

func (db *MySQL) FormatArgForQueryString(arg any) string {
	if arg == "NULL" || arg == "DEFAULT" {
		return fmt.Sprintf("%v", arg)
	}

	switch v := arg.(type) {
	case int, int64:
		return fmt.Sprintf("%d", v)
	case float64, float32:
		s := fmt.Sprintf("%f", v)
		trimmed := strings.TrimRight(s, "0")
		if strings.HasSuffix(trimmed, ".") {
			trimmed += "0"
		}
		return trimmed
	case string:
		escaped := strings.ReplaceAll(v, "'", "''")
		return fmt.Sprintf("'%s'", escaped)
	case []byte:
		escaped := strings.ReplaceAll(string(v), "'", "''")
		return fmt.Sprintf("'%s'", escaped)
	default:
		return fmt.Sprintf("%v", v)
	}
}

func (db *MySQL) FormatReference(reference string) string {
	return myQuoteIdent(reference)
}

func (db *MySQL) FormatPlaceholder(_ int) string {
	return "?"
}

func (db *MySQL) GetFunctions(_ string) (map[string][]string, error) {
	return nil, errors.New("not implemented")
}

func (db *MySQL) GetProcedures(_ string) (map[string][]string, error) {
	return nil, errors.New("not implemented")
}

func (db *MySQL) GetViews(database string) (map[string][]string, error) {
	if database == "" {
		return nil, errors.New("database name is required")
	}

	rows, err := db.Connection.Query(fmt.Sprintf("SHOW FULL TABLES FROM %s WHERE Table_type = 'VIEW'", myQuoteIdent(database)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	views := make(map[string][]string)
	for rows.Next() {
		var view, tableType string
		err = rows.Scan(&view, &tableType)
		if err != nil {
			return nil, err
		}

		views[database] = append(views[database], view)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return views, nil
}

func (db *MySQL) SupportsProgramming() bool {
	return false
}

func (db *MySQL) UseSchemas() bool {
	return false
}

func (db *MySQL) GetFunctionDefinition(_ string, _ string) (string, error) {
	return "", errors.New("not implemented")
}

func (db *MySQL) GetProcedureDefinition(_ string, _ string) (string, error) {
	return "", errors.New("not implemented")
}

func (db *MySQL) GetViewDefinition(database string, name string) (string, error) {
	if database == "" {
		return "", errors.New("database name is required")
	}
	if name == "" {
		return "", errors.New("view name is required")
	}

	return db.showCreate(fmt.Sprintf("SHOW CREATE VIEW %s", db.formatTableName(database, name)), "Create View")
}

func (db *MySQL) GetTableDDL(database, table string) (string, error) {
	if database == "" {
		return "", errors.New("database name is required")
	}
	if table == "" {
		return "", errors.New("table name is required")
	}

	return db.showCreate(fmt.Sprintf("SHOW CREATE TABLE %s", db.formatTableName(database, table)), "Create Table")
}

// showCreate runs a SHOW CREATE statement and extracts the named column, since
// the result's column count varies by server version and object type.
func (db *MySQL) showCreate(query, column string) (string, error) {
	rows, err := db.Connection.Query(query)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return "", err
	}

	idx := -1
	for i, c := range columns {
		if c == column {
			idx = i
		}
	}
	if idx == -1 {
		return "", fmt.Errorf("column %q missing from result", column)
	}

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", err
		}
		return "", errors.New("no rows returned")
	}

	rowValues := make([]any, len(columns))
	for i := range columns {
		rowValues[i] = new(sql.RawBytes)
	}
	if err := rows.Scan(rowValues...); err != nil {
		return "", err
	}

	result := string(*rowValues[idx].(*sql.RawBytes))
	if err := rows.Err(); err != nil {
		return "", err
	}

	return result, nil
}
