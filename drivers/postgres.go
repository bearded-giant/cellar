package drivers

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/bearded-giant/cellar/helpers/logger"
	"github.com/bearded-giant/cellar/models"
)

type Postgres struct {
	Connection      *sql.DB
	Provider        string
	CurrentDatabase string
	Urlstr          string

	// cfg is the parsed config every pool derives from, so TLS settings and URL
	// params reach the other databases too. nil when Connection was injected.
	cfg *pgx.ConnConfig

	mu          sync.Mutex
	pools       map[string]*sql.DB
	session     *sql.Conn
	sessionUsed time.Time
	// read by the UI on every render, so it must not wait on mu
	txStatus atomic.Int32
}

const (
	pgConnectTimeout = 10 * time.Second
	pgMaxConns       = 5
	pgMaxIdleTime    = 5 * time.Minute
	// a session idle this long is pinged before reuse: servers, NATs and
	// scale-to-zero hosts drop idle connections without telling the client
	pgSessionIdleCheck = 5 * time.Second
	// how long the server gets to acknowledge a cancel before the connection is abandoned
	pgCancelGrace = 5 * time.Second
)

// ErrTransactionLost is returned when the editor's connection dropped while a
// transaction was open: the server rolled it back, so the statement is not run.
var ErrTransactionLost = errors.New("connection lost: the open transaction was rolled back, statement not run")

func (db *Postgres) TestConnection(urlstr string) error {
	return db.Connect(urlstr)
}

// newPostgresConfig parses a connection URL and applies cellar's defaults.
func newPostgresConfig(urlstr string) (*pgx.ConnConfig, error) {
	// pgx only knows postgres:// and postgresql://; keep the pg:// and pgsql:// aliases working
	if u, err := url.Parse(urlstr); err == nil && (u.Scheme == "pg" || u.Scheme == "pgsql") {
		u.Scheme = "postgres"
		urlstr = u.String()
	}
	cfg, err := pgx.ParseConfig(urlstr)
	if err != nil {
		return nil, err
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = pgConnectTimeout
	}
	if _, ok := cfg.RuntimeParams["application_name"]; !ok {
		cfg.RuntimeParams["application_name"] = "cellar"
	}
	// no server-side prepared statements: they break under transaction poolers
	// and go stale when the schema changes mid-session
	cfg.DefaultQueryExecMode = pgx.QueryExecModeExec
	// a cancelled context cancels the query on the server and keeps the
	// connection, so esc does not cost the editor its session
	cfg.BuildContextWatcherHandler = func(pc *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{Conn: pc, DeadlineDelay: pgCancelGrace}
	}
	return cfg, nil
}

func (db *Postgres) Connect(urlstr string) error {
	db.SetProvider(DriverPostgres)

	cfg, err := newPostgresConfig(urlstr)
	if err != nil {
		return err
	}
	pool := db.open(cfg)

	// sslmode=prefer may try twice (TLS, then plain), each bounded by ConnectTimeout
	ctx, cancel := context.WithTimeout(context.Background(), 2*cfg.ConnectTimeout)
	defer cancel()

	database := ""
	if err := pool.QueryRowContext(ctx, "SELECT current_database()").Scan(&database); err != nil {
		_ = pool.Close()
		return err
	}

	db.cfg = cfg
	db.Connection = pool
	db.Urlstr = urlstr
	db.CurrentDatabase = database

	return nil
}

// configFor is the connect-time config pointed at another database: TLS
// settings, runtime params and timeouts carry over unchanged.
func (db *Postgres) configFor(database string) *pgx.ConnConfig {
	cfg := db.cfg.Copy()
	cfg.Database = database
	return cfg
}

func (db *Postgres) open(cfg *pgx.ConnConfig) *sql.DB {
	pool := stdlib.OpenDB(*cfg)
	pool.SetMaxOpenConns(pgMaxConns)
	pool.SetConnMaxIdleTime(pgMaxIdleTime)
	return pool
}

func (db *Postgres) Close() error {
	db.mu.Lock()
	defer db.mu.Unlock()

	var errs []error
	if db.session != nil {
		errs = append(errs, db.session.Close())
		db.session = nil
	}
	for name, pool := range db.pools {
		errs = append(errs, pool.Close())
		delete(db.pools, name)
	}
	if db.Connection != nil {
		errs = append(errs, db.Connection.Close())
	}
	return errors.Join(errs...)
}

func (db *Postgres) GetDatabases() ([]string, error) {
	rows, err := db.Connection.Query("SELECT datname FROM pg_database WHERE datallowconn AND has_database_privilege(current_user, datname, 'CONNECT');")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var databases []string
	for rows.Next() {
		var database string
		err := rows.Scan(&database)
		if err != nil {
			return nil, err
		}
		databases = append(databases, database)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return databases, nil
}

func (db *Postgres) GetTables(database string) (map[string][]string, error) {
	if database == "" {
		return nil, errors.New("database name is required")
	}

	conn, err := db.connectionFor(database)
	if err != nil {
		return nil, err
	}

	query := "SELECT table_name, table_schema FROM information_schema.tables WHERE table_catalog = $1 AND table_type = 'BASE TABLE'"
	rows, err := conn.Query(query, database)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tables := make(map[string][]string)
	for rows.Next() {
		var (
			tableName   string
			tableSchema string
		)
		if err := rows.Scan(&tableName, &tableSchema); err != nil {
			return nil, err
		}

		tables[tableSchema] = append(tables[tableSchema], tableName)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return tables, nil
}

func (db *Postgres) GetTableColumns(database, table string) ([][]string, error) {
	if database == "" {
		return nil, errors.New("database name is required")
	}
	if table == "" {
		return nil, errors.New("table name is required")
	}

	splitTableString := strings.Split(table, ".")

	if len(splitTableString) == 1 {
		return nil, errors.New("table must be in the format schema.table")
	}

	conn, err := db.connectionFor(database)
	if err != nil {
		return nil, err
	}

	tableSchema := splitTableString[0]
	tableName := splitTableString[1]

	query := "SELECT c.column_name, c.data_type, c.is_nullable, c.column_default, COALESCE(pd.description, '') as comment FROM information_schema.columns c LEFT JOIN pg_class pc ON pc.relname = c.table_name AND pc.relnamespace = (SELECT oid FROM pg_namespace WHERE nspname = c.table_schema) LEFT JOIN pg_namespace pn ON pn.nspname = c.table_schema AND pn.oid = pc.relnamespace LEFT JOIN pg_description pd ON pd.objoid = pc.oid AND pd.objsubid = c.ordinal_position WHERE c.table_catalog = $1 AND c.table_schema = $2 AND c.table_name = $3 ORDER by c.ordinal_position"

	rows, err := conn.Query(query, database, tableSchema, tableName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	results := [][]string{columns}
	for rows.Next() {
		rowValues := make([]any, len(columns))

		for i := range columns {
			rowValues[i] = new(sql.RawBytes)
		}

		if err := rows.Scan(rowValues...); err != nil {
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

func (db *Postgres) GetConstraints(database, table string) ([][]string, error) {
	if database == "" {
		return nil, errors.New("database name is required")
	}
	if table == "" {
		return nil, errors.New("table name is required")
	}

	splitTableString := strings.Split(table, ".")
	if len(splitTableString) == 1 {
		return nil, errors.New("table must be in the format schema.table")
	}

	conn, err := db.connectionFor(database)
	if err != nil {
		return nil, err
	}

	tableSchema := splitTableString[0]
	tableName := splitTableString[1]

	rows, err := conn.Query(fmt.Sprintf(`
        SELECT
            tc.constraint_name,
            kcu.column_name,
            tc.constraint_type
        FROM
            information_schema.table_constraints AS tc
            JOIN information_schema.key_column_usage AS kcu ON tc.constraint_name = kcu.constraint_name
            AND tc.table_schema = kcu.table_schema
            JOIN information_schema.constraint_column_usage AS ccu ON ccu.constraint_name = tc.constraint_name
            AND ccu.table_schema = tc.table_schema
        WHERE
            NOT tc.constraint_type = 'FOREIGN KEY'
			AND tc.table_schema = '%s'
            AND tc.table_name = '%s'
            `, tableSchema, tableName))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	constraints := [][]string{columns}
	for rows.Next() {
		rowValues := make([]any, len(columns))
		for i := range columns {
			rowValues[i] = new(sql.RawBytes)
		}

		if err := rows.Scan(rowValues...); err != nil {
			return nil, err
		}

		var row []string
		for _, col := range rowValues {
			row = append(row, string(*col.(*sql.RawBytes)))
		}

		constraints = append(constraints, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return constraints, nil
}

func (db *Postgres) GetForeignKeys(database, table string) ([][]string, error) {
	if database == "" {
		return nil, errors.New("database name is required")
	}
	if table == "" {
		return nil, errors.New("table name is required")
	}

	splitTableString := strings.Split(table, ".")
	if len(splitTableString) == 1 {
		return nil, errors.New("table must be in the format schema.table")
	}

	conn, err := db.connectionFor(database)
	if err != nil {
		return nil, err
	}

	tableSchema := splitTableString[0]
	tableName := splitTableString[1]

	rows, err := conn.Query(fmt.Sprintf(`
        SELECT
            con.conname AS constraint_name,
            src_att.attname AS column_name,
            ref_ns.nspname AS foreign_table_schema,
            ref_cls.relname AS foreign_table_name,
            ref_att.attname AS foreign_column_name
        FROM pg_constraint con
        JOIN pg_class src_cls ON src_cls.oid = con.conrelid
        JOIN pg_namespace src_ns ON src_ns.oid = src_cls.relnamespace
        JOIN pg_class ref_cls ON ref_cls.oid = con.confrelid
        JOIN pg_namespace ref_ns ON ref_ns.oid = ref_cls.relnamespace
        JOIN LATERAL unnest(con.conkey, con.confkey) AS fk(src_attnum, ref_attnum) ON true
        JOIN pg_attribute src_att ON src_att.attrelid = con.conrelid AND src_att.attnum = fk.src_attnum
        JOIN pg_attribute ref_att ON ref_att.attrelid = con.confrelid AND ref_att.attnum = fk.ref_attnum
        WHERE con.contype = 'f'
          AND src_ns.nspname = '%s'
          AND src_cls.relname = '%s'
        ORDER BY con.conname, src_att.attnum
  `, tableSchema, tableName))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	foreignKeys := [][]string{columns}
	for rows.Next() {
		rowValues := make([]any, len(columns))
		for i := range columns {
			rowValues[i] = new(sql.RawBytes)
		}

		if err := rows.Scan(rowValues...); err != nil {
			return nil, err
		}

		var row []string
		for _, col := range rowValues {
			row = append(row, string(*col.(*sql.RawBytes)))
		}

		foreignKeys = append(foreignKeys, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return foreignKeys, nil
}

func (db *Postgres) GetIndexes(database, table string) ([][]string, error) {
	if database == "" {
		return nil, errors.New("database name is required")
	}
	if table == "" {
		return nil, errors.New("table name is required")
	}

	splitTableString := strings.Split(table, ".")
	if len(splitTableString) == 1 {
		return nil, errors.New("table must be in the format schema.table")
	}

	conn, err := db.connectionFor(database)
	if err != nil {
		return nil, err
	}

	tableSchema := splitTableString[0]
	tableName := splitTableString[1]

	rows, err := conn.Query(fmt.Sprintf(`
        SELECT
            i.relname AS index_name,
            a.attname AS column_name,
            am.amname AS type
        FROM
            pg_namespace n,
            pg_class t,
            pg_class i,
            pg_index ix,
            pg_attribute a,
            pg_am am
        WHERE
            t.oid = ix.indrelid
            and i.oid = ix.indexrelid
            and a.attrelid = t.oid
            and a.attnum = ANY(ix.indkey)
            and t.relkind = 'r'
            and am.oid = i.relam
          	and n.oid = t.relnamespace
            and n.nspname = '%s'
            and t.relname = '%s'
        ORDER BY
            t.relname,
            i.relname
  `, tableSchema, tableName))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	indexes := [][]string{columns}
	for rows.Next() {
		rowValues := make([]any, len(columns))
		for i := range columns {
			rowValues[i] = new(sql.RawBytes)
		}

		if err := rows.Scan(rowValues...); err != nil {
			return nil, err
		}

		var row []string
		for _, col := range rowValues {
			row = append(row, string(*col.(*sql.RawBytes)))
		}

		indexes = append(indexes, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return indexes, nil
}

func (db *Postgres) GetRecords(ctx context.Context, database, table, where, sort string, offset, limit int) (records [][]string, totalRecords int, queryString string, err error) {
	if database == "" {
		return nil, 0, "", errors.New("database name is required")
	}
	if table == "" {
		return nil, 0, "", errors.New("table name is required")
	}

	formattedTableName, err := db.formatTableName(table)
	if err != nil {
		return nil, 0, "", err
	}

	conn, err := db.connectionFor(database)
	if err != nil {
		return nil, 0, "", err
	}

	queryString = "SELECT * FROM "
	queryString += formattedTableName

	if where != "" {
		queryString += fmt.Sprintf(" %s", where)
	}

	if sort != "" {
		queryString += fmt.Sprintf(" ORDER BY %s", sort)
	}

	queryString += " LIMIT $1 OFFSET $2"

	if limit == 0 {
		limit = DefaultRowLimit
	}

	paginatedRows, err := conn.QueryContext(ctx, queryString, limit, offset)
	if err != nil {
		return nil, 0, queryString, err
	}
	defer paginatedRows.Close()

	columns, columnsError := paginatedRows.Columns()
	if columnsError != nil {
		return nil, 0, queryString, columnsError
	}

	records = [][]string{columns}
	for paginatedRows.Next() {
		nullStringSlice := make([]sql.NullString, len(columns))

		rowValues := make([]any, len(columns))
		for i := range nullStringSlice {
			rowValues[i] = &nullStringSlice[i]
		}

		if err := paginatedRows.Scan(rowValues...); err != nil {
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

		records = append(records, row)
	}

	if err := paginatedRows.Err(); err != nil {
		return nil, 0, queryString, err
	}
	// close to release the connection
	if err := paginatedRows.Close(); err != nil {
		return nil, 0, queryString, err
	}

	countQuery := "SELECT COUNT(*) FROM "
	countQuery += formattedTableName

	if where != "" {
		countQuery += fmt.Sprintf(" %s", where)
	}

	countRow := conn.QueryRowContext(ctx, countQuery)

	if err := countRow.Scan(&totalRecords); err != nil {
		return records, 0, queryString, err
	}

	// Replace the limit and offset with actual values in the query string
	queryString = strings.Replace(queryString, "$1", strconv.Itoa(limit), 1)
	queryString = strings.Replace(queryString, "$2", strconv.Itoa(offset), 1)

	return records, totalRecords, queryString, nil
}

func (db *Postgres) ExecuteDMLStatement(ctx context.Context, query string) (result string, err error) {
	err = db.withSession(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, query, pgx.QueryExecModeSimpleProtocol)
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

func (db *Postgres) ExecuteQuery(ctx context.Context, query string, limit int) (results [][]string, total int, err error) {
	err = db.withSession(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, query, pgx.QueryExecModeSimpleProtocol)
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
			rowValues := make([]any, len(columns))
			for i := range columns {
				rowValues[i] = new(sql.RawBytes)
			}

			if err := rows.Scan(rowValues...); err != nil {
				return err
			}

			var row []string
			for _, col := range rowValues {
				row = append(row, string(*col.(*sql.RawBytes)))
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

// sessionConn returns the connection pinned to the SQL editor. BEGIN, SET and
// temp tables hold across runs there, and a failed transaction cannot poison
// the pooled metadata queries.
func (db *Postgres) sessionConn(ctx context.Context) (*sql.Conn, error) {
	db.mu.Lock()
	defer db.mu.Unlock()

	if db.session != nil && time.Since(db.sessionUsed) > pgSessionIdleCheck {
		if err := db.session.PingContext(ctx); err != nil {
			if db.dropSessionLocked() {
				return nil, ErrTransactionLost
			}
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

// dropSessionLocked discards the pinned connection and reports whether a
// transaction went down with it.
func (db *Postgres) dropSessionLocked() (lostTransaction bool) {
	status := db.txStatus.Swap(0)
	lostTransaction = status == 'T' || status == 'E'
	if db.session != nil {
		_ = db.session.Close()
	}
	db.session = nil
	return lostTransaction
}

// withSession runs fn on the editor connection, reopening it once when the
// driver reports it dead before the statement was sent (safe to retry).
func (db *Postgres) withSession(ctx context.Context, fn func(*sql.Conn) error) error {
	for attempt := 0; ; attempt++ {
		conn, err := db.sessionConn(ctx)
		if err != nil {
			return err
		}
		err = fn(conn)
		if attempt == 0 && (errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone)) {
			db.mu.Lock()
			lost := db.dropSessionLocked()
			db.mu.Unlock()
			if lost {
				return ErrTransactionLost
			}
			continue
		}
		db.recordTxStatus(conn)
		return err
	}
}

func (db *Postgres) recordTxStatus(conn *sql.Conn) {
	status := int32(0)
	_ = conn.Raw(func(dc any) error {
		if c, ok := dc.(*stdlib.Conn); ok {
			status = int32(c.Conn().PgConn().TxStatus())
		}
		return nil
	})
	db.txStatus.Store(status)
}

// TxStatus reports the editor session's transaction state: "" when idle,
// "open" inside a transaction, "failed" once a statement in it has errored.
func (db *Postgres) TxStatus() string {
	switch db.txStatus.Load() {
	case 'T':
		return "open"
	case 'E':
		return "failed"
	}
	return ""
}

func (db *Postgres) GetPrimaryKeyColumnNames(database, table string) ([]string, error) {
	if database == "" {
		return nil, errors.New("database name is required")
	}
	if table == "" {
		return nil, errors.New("table name is required")
	}

	splitTableString := strings.Split(table, ".")
	if len(splitTableString) != 2 {
		return nil, errors.New("table must be in the format schema.table")
	}

	schemaName := splitTableString[0]
	tableName := splitTableString[1]

	conn, err := db.connectionFor(database)
	if err != nil {
		return nil, err
	}

	row, err := conn.Query(`
		SELECT
			a.attname AS column_name
		FROM
			pg_index i
			JOIN pg_class c ON c.oid = i.indrelid
			JOIN pg_attribute a ON a.attrelid = c.oid
				AND a.attnum = ANY (i.indkey)
			JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE
			relname = $2 AND nspname = $1 AND indisprimary
	`, schemaName, tableName)
	if err != nil {
		logger.Error("GetPrimaryKeyColumnNames", map[string]any{"error": err.Error()})
		return nil, err
	}

	defer row.Close()

	var primaryKeyColumnName []string
	for row.Next() {
		var colName string
		err = row.Scan(&colName)
		if err != nil {
			return nil, err
		}

		if row.Err() != nil {
			return nil, row.Err()
		}

		primaryKeyColumnName = append(primaryKeyColumnName, colName)
	}

	if row.Err() != nil {
		return nil, row.Err()
	}

	return primaryKeyColumnName, nil
}

func (db *Postgres) SetProvider(provider string) {
	db.Provider = provider
}

func (db *Postgres) GetProvider() string {
	return db.Provider
}

// connectionFor returns the pool for database, opening one on first use. Each
// pool shares the connect-time config, so only the database name differs.
func (db *Postgres) connectionFor(database string) (*sql.DB, error) {
	if database == db.CurrentDatabase {
		return db.Connection, nil
	}
	if db.cfg == nil {
		return nil, fmt.Errorf("not connected: cannot reach database %q", database)
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	if pool, ok := db.pools[database]; ok {
		return pool, nil
	}
	pool := db.open(db.configFor(database))
	if db.pools == nil {
		db.pools = map[string]*sql.DB{}
	}
	db.pools[database] = pool
	return pool, nil
}

func (db *Postgres) formatTableName(table string) (string, error) {
	splitTableString := strings.Split(table, ".")

	if len(splitTableString) == 1 {
		return "", errors.New("table must be in the format schema.table")
	}

	tableSchema := splitTableString[0]
	tableName := splitTableString[1]

	return fmt.Sprintf("\"%s\".\"%s\"", tableSchema, tableName), nil
}

func (db *Postgres) FormatArg(arg any, colType models.CellValueType) any {
	if colType == models.Null {
		return sql.NullString{
			String: "",
			Valid:  false,
		}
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
			trimmed := strings.TrimRight(s, "0")
			if strings.HasSuffix(trimmed, ".") {
				trimmed += "0"
			}
			return trimmed
		case string:
			return v
		case []byte:
			return string(v)
		case nil:
			return sql.NullString{
				String: "",
				Valid:  false,
			}
		default:
			return fmt.Sprintf("%v", v)
		}
	}

	return fmt.Sprintf("%v", arg)
}

func (db *Postgres) FormatArgForQueryString(arg any) string {
	switch v := arg.(type) {
	case string:
		if v == "NULL" || v == "DEFAULT" {
			return v
		}
		escaped := strings.ReplaceAll(v, "'", "''")
		return "'" + escaped + "'"
	case sql.NullString:
		if !v.Valid {
			return "NULL"
		}
		escaped := strings.ReplaceAll(v.String, "'", "''")
		return "'" + escaped + "'"
	default:
		return fmt.Sprintf("%v", v)
	}
}

// pgQuoteIdent quotes an identifier with SQL doubling ("" not Go escapes), so
// embedded quotes survive a round-trip into runnable DDL.
func pgQuoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func (db *Postgres) FormatReference(reference string) string {
	return pgQuoteIdent(reference)
}

func (db *Postgres) FormatPlaceholder(index int) string {
	return fmt.Sprintf("$%d", index)
}

func (db *Postgres) GetFunctions(_ string) (map[string][]string, error) {
	return nil, errors.New("not implemented")
}

func (db *Postgres) GetProcedures(_ string) (map[string][]string, error) {
	return nil, errors.New("not implemented")
}

func (db *Postgres) GetViews(database string) (map[string][]string, error) {
	if database == "" {
		return nil, errors.New("database name is required")
	}

	conn, err := db.connectionFor(database)
	if err != nil {
		return nil, err
	}

	// matviews are absent from information_schema; pg_matviews fills them in
	// unmarked so name-based definition lookup works for both kinds
	query := "SELECT table_name, table_schema FROM information_schema.tables WHERE table_catalog = $1 AND table_type = 'VIEW' UNION ALL SELECT matviewname, schemaname FROM pg_matviews"
	rows, err := conn.Query(query, database)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	views := make(map[string][]string)
	for rows.Next() {
		var (
			viewName   string
			viewSchema string
		)
		if err := rows.Scan(&viewName, &viewSchema); err != nil {
			return nil, err
		}

		views[viewSchema] = append(views[viewSchema], viewName)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return views, nil
}

func (db *Postgres) SupportsProgramming() bool {
	return false
}

func (db *Postgres) UseSchemas() bool {
	return true
}

func (db *Postgres) GetFunctionDefinition(_ string, _ string) (string, error) {
	return "", errors.New("not implemented")
}

func (db *Postgres) GetProcedureDefinition(_ string, _ string) (string, error) {
	return "", errors.New("not implemented")
}

func (db *Postgres) GetViewDefinition(database string, name string) (string, error) {
	if database == "" {
		return "", errors.New("database name is required")
	}
	if name == "" {
		return "", errors.New("view name is required")
	}

	splitViewString := strings.Split(name, ".")
	if len(splitViewString) != 2 {
		return "", errors.New("view must be in the format schema.view")
	}

	conn, err := db.connectionFor(database)
	if err != nil {
		return "", err
	}

	viewSchema := splitViewString[0]
	viewName := splitViewString[1]

	var definition string
	err = conn.QueryRow("SELECT definition FROM pg_matviews WHERE schemaname = $1 AND matviewname = $2", viewSchema, viewName).Scan(&definition)
	if err == nil {
		return strings.TrimSpace(definition), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	err = conn.QueryRow("SELECT pg_get_viewdef(format('%I.%I', $1::text, $2::text)::regclass, true)", viewSchema, viewName).Scan(&definition)
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(definition), nil
}

func (db *Postgres) GetTableDDL(database, table string) (string, error) {
	if database == "" {
		return "", errors.New("database name is required")
	}
	if table == "" {
		return "", errors.New("table name is required")
	}

	splitTableString := strings.Split(table, ".")
	if len(splitTableString) != 2 {
		return "", errors.New("table must be in the format schema.table")
	}

	conn, err := db.connectionFor(database)
	if err != nil {
		return "", err
	}

	tableSchema := splitTableString[0]
	tableName := splitTableString[1]

	colQuery := "SELECT a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull, COALESCE(pg_get_expr(ad.adbin, ad.adrelid), '') FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum"
	colRows, err := conn.Query(colQuery, tableSchema, tableName)
	if err != nil {
		return "", err
	}
	defer colRows.Close()

	var defs []string
	for colRows.Next() {
		var (
			colName    string
			colType    string
			notNull    bool
			defaultVal string
		)
		if err := colRows.Scan(&colName, &colType, &notNull, &defaultVal); err != nil {
			return "", err
		}
		line := fmt.Sprintf("    %s %s", pgQuoteIdent(colName), colType)
		if notNull {
			line += " NOT NULL"
		}
		if defaultVal != "" {
			line += " DEFAULT " + defaultVal
		}
		defs = append(defs, line)
	}
	if err := colRows.Err(); err != nil {
		return "", err
	}
	if len(defs) == 0 {
		return "", fmt.Errorf("table %s.%s not found", tableSchema, tableName)
	}

	pkQuery := "SELECT con.conname, pg_get_constraintdef(con.oid) FROM pg_constraint con JOIN pg_class c ON c.oid = con.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE con.contype = 'p' AND n.nspname = $1 AND c.relname = $2"
	var pkName, pkDef string
	err = conn.QueryRow(pkQuery, tableSchema, tableName).Scan(&pkName, &pkDef)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if err == nil {
		defs = append(defs, fmt.Sprintf("    CONSTRAINT %s %s", pgQuoteIdent(pkName), pkDef))
	}

	stmts := []string{fmt.Sprintf("CREATE TABLE %s.%s (\n%s\n);", pgQuoteIdent(tableSchema), pgQuoteIdent(tableName), strings.Join(defs, ",\n"))}

	fkQuery := "SELECT con.conname, pg_get_constraintdef(con.oid) FROM pg_constraint con JOIN pg_class c ON c.oid = con.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE con.contype = 'f' AND n.nspname = $1 AND c.relname = $2 ORDER BY con.conname"
	fkRows, err := conn.Query(fkQuery, tableSchema, tableName)
	if err != nil {
		return "", err
	}
	defer fkRows.Close()

	for fkRows.Next() {
		var fkName, fkDef string
		if err := fkRows.Scan(&fkName, &fkDef); err != nil {
			return "", err
		}
		stmts = append(stmts, fmt.Sprintf("ALTER TABLE %s.%s ADD CONSTRAINT %s %s;", pgQuoteIdent(tableSchema), pgQuoteIdent(tableName), pgQuoteIdent(fkName), fkDef))
	}
	if err := fkRows.Err(); err != nil {
		return "", err
	}

	idxQuery := "SELECT indexname, indexdef FROM pg_indexes WHERE schemaname = $1 AND tablename = $2 ORDER BY indexname"
	idxRows, err := conn.Query(idxQuery, tableSchema, tableName)
	if err != nil {
		return "", err
	}
	defer idxRows.Close()

	for idxRows.Next() {
		var idxName, idxDef string
		if err := idxRows.Scan(&idxName, &idxDef); err != nil {
			return "", err
		}
		// the pk's backing index is already covered by the CONSTRAINT line
		if idxName == pkName {
			continue
		}
		stmts = append(stmts, idxDef+";")
	}
	if err := idxRows.Err(); err != nil {
		return "", err
	}

	return strings.Join(stmts, "\n\n"), nil
}
