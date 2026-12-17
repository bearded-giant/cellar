package drivers

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/bearded-giant/cellar/helpers/logger"
	"github.com/bearded-giant/cellar/models"
)

type Postgres struct {
	Connection      *sql.DB
	Provider        string
	CurrentDatabase string
	Urlstr          string

	// shared by every pool so tls settings and url params reach the other databases; nil when Connection was injected
	cfg         *pgx.ConnConfig
	readOnly    bool
	dial        pgconn.DialFunc
	stmtTimeout time.Duration

	mu          sync.Mutex
	pools       map[string]*sql.DB
	session     *sql.Conn
	sessionUsed time.Time
	// read by the UI on every render, so it must not wait on mu
	txStatus atomic.Int32

	// not mu: a notice can arrive while sessionConn holds it for a ping
	noticeMu  sync.Mutex
	notices   []string
	sessionPg atomic.Pointer[pgconn.PgConn]
}

const (
	pgConnectTimeout = 10 * time.Second
	pgMaxConns       = 5
	pgMaxIdleTime    = 5 * time.Minute
	// servers, nats and scale-to-zero hosts drop idle connections silently, so an idle session is pinged before reuse
	pgSessionIdleCheck       = 5 * time.Second
	pgCancelGrace            = 5 * time.Second
	pgCountEstimateThreshold = 1_000_000
	// a loop that raises on every row must not grow the list without bound
	pgMaxNotices = 1000
)

var ErrTransactionLost = errors.New("connection lost: the open transaction was rolled back, statement not run")

func (db *Postgres) TestConnection(urlstr string) error {
	return db.Connect(urlstr)
}

func newPostgresConfig(urlstr string) (*pgx.ConnConfig, error) {
	if u, err := url.Parse(urlstr); err == nil && u.Scheme != "" {
		// pgx only knows postgres:// and postgresql://; keep the pg:// and pgsql:// aliases working
		if u.Scheme == "pg" || u.Scheme == "pgsql" {
			u.Scheme = "postgres"
		}
		// pgx defaults to sslmode=prefer, which falls back to plaintext without a word;
		// unix sockets (no host, or a path) carry no tls
		q := u.Query()
		socket := u.Hostname() == "" || strings.HasPrefix(q.Get("host"), "/")
		if !q.Has("sslmode") && os.Getenv("PGSSLMODE") == "" && !socket {
			q.Set("sslmode", "require")
			u.RawQuery = q.Encode()
		}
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
	// no server-side prepared statements: they break under transaction poolers and go stale on schema changes
	cfg.DefaultQueryExecMode = pgx.QueryExecModeExec
	// cancel on the server and keep the connection, so esc does not cost the editor its session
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
	if db.dial != nil {
		cfg.DialFunc = db.dial
		// the far side resolves the name: a private hostname need not resolve here
		cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) {
			return []string{host}, nil
		}
	}
	cfg.OnNotice = db.onNotice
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

func (db *Postgres) configFor(database string) *pgx.ConnConfig {
	cfg := db.cfg.Copy()
	cfg.Database = database
	return cfg
}

// must be called before Connect
func (db *Postgres) SetDialFunc(dial func(ctx context.Context, network, addr string) (net.Conn, error)) {
	db.dial = dial
}

// must be called before Connect
func (db *Postgres) SetReadOnly(readOnly bool) {
	db.readOnly = readOnly
}

// must be called before Connect
func (db *Postgres) SetStatementTimeout(d time.Duration) {
	db.stmtTimeout = d
}

func (db *Postgres) open(cfg *pgx.ConnConfig) *sql.DB {
	var opts []stdlib.OptionOpenDB
	if db.readOnly {
		// set after connecting: poolers reject startup parameters they do not know
		opts = append(opts, stdlib.OptionAfterConnect(func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, "SET default_transaction_read_only = on")
			return err
		}))
	}
	pool := stdlib.OpenDB(*cfg, opts...)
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

// splits at the first dot: table names may contain dots, schema names may not
func splitTableRef(ref string) (schema, table string, err error) {
	schema, table, ok := strings.Cut(ref, ".")
	if !ok || schema == "" || table == "" {
		return "", "", errors.New("table must be in the format schema.table")
	}
	return schema, table, nil
}

func (db *Postgres) tableConn(database, ref string) (conn *sql.DB, schema, table string, err error) {
	if database == "" {
		return nil, "", "", errors.New("database name is required")
	}
	if ref == "" {
		return nil, "", "", errors.New("table name is required")
	}
	if schema, table, err = splitTableRef(ref); err != nil {
		return nil, "", "", err
	}
	if conn, err = db.connectionFor(database); err != nil {
		return nil, "", "", err
	}
	return conn, schema, table, nil
}

func queryStrings(conn *sql.DB, query string, args ...any) ([][]string, error) {
	rows, err := conn.Query(query, args...)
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
		values := make([]sql.NullString, len(columns))
		dest := make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := make([]string, len(columns))
		for i, v := range values {
			row[i] = v.String
		}
		results = append(results, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

const pgColumnsQuery = `SELECT a.attname AS column_name, format_type(a.atttypid, a.atttypmod) AS data_type, CASE WHEN a.attnotnull THEN 'NO' ELSE 'YES' END AS is_nullable, COALESCE(pg_get_expr(ad.adbin, ad.adrelid), '') AS column_default, COALESCE(col_description(a.attrelid, a.attnum), '') AS comment FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum`

func (db *Postgres) GetTableColumns(database, table string) ([][]string, error) {
	conn, schema, name, err := db.tableConn(database, table)
	if err != nil {
		return nil, err
	}
	return queryStrings(conn, pgColumnsQuery, schema, name)
}

// not-null constraints (pg18 catalogs them) would only repeat the columns list
const pgConstraintsQuery = `SELECT con.conname AS constraint_name, COALESCE(att.attname, '') AS column_name, CASE con.contype WHEN 'p' THEN 'PRIMARY KEY' WHEN 'u' THEN 'UNIQUE' WHEN 'c' THEN 'CHECK' WHEN 'x' THEN 'EXCLUDE' ELSE con.contype::text END AS constraint_type, pg_get_constraintdef(con.oid) AS definition FROM pg_constraint con JOIN pg_class c ON c.oid = con.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace LEFT JOIN LATERAL unnest(con.conkey) WITH ORDINALITY AS k(attnum, ord) ON true LEFT JOIN pg_attribute att ON att.attrelid = con.conrelid AND att.attnum = k.attnum WHERE con.contype NOT IN ('f', 'n') AND n.nspname = $1 AND c.relname = $2 ORDER BY con.conname, k.ord`

func (db *Postgres) GetConstraints(database, table string) ([][]string, error) {
	conn, schema, name, err := db.tableConn(database, table)
	if err != nil {
		return nil, err
	}
	return queryStrings(conn, pgConstraintsQuery, schema, name)
}

const pgForeignKeysQuery = `SELECT con.conname AS constraint_name, src_att.attname AS column_name, ref_ns.nspname AS foreign_table_schema, ref_cls.relname AS foreign_table_name, ref_att.attname AS foreign_column_name FROM pg_constraint con JOIN pg_class src_cls ON src_cls.oid = con.conrelid JOIN pg_namespace src_ns ON src_ns.oid = src_cls.relnamespace JOIN pg_class ref_cls ON ref_cls.oid = con.confrelid JOIN pg_namespace ref_ns ON ref_ns.oid = ref_cls.relnamespace JOIN LATERAL unnest(con.conkey, con.confkey) WITH ORDINALITY AS fk(src_attnum, ref_attnum, ord) ON true JOIN pg_attribute src_att ON src_att.attrelid = con.conrelid AND src_att.attnum = fk.src_attnum JOIN pg_attribute ref_att ON ref_att.attrelid = con.confrelid AND ref_att.attnum = fk.ref_attnum WHERE con.contype = 'f' AND src_ns.nspname = $1 AND src_cls.relname = $2 ORDER BY con.conname, fk.ord`

func (db *Postgres) GetForeignKeys(database, table string) ([][]string, error) {
	conn, schema, name, err := db.tableConn(database, table)
	if err != nil {
		return nil, err
	}
	return queryStrings(conn, pgForeignKeysQuery, schema, name)
}

// no relkind filter, so partitioned tables and matviews list too
const pgIndexesQuery = `SELECT i.relname AS index_name, COALESCE(a.attname::text, pg_get_indexdef(ix.indexrelid, k.ord, true)) AS column_name, am.amname AS type, CASE WHEN ix.indisunique THEN 'YES' ELSE 'NO' END AS is_unique FROM pg_index ix JOIN pg_class t ON t.oid = ix.indrelid JOIN pg_namespace n ON n.oid = t.relnamespace JOIN pg_class i ON i.oid = ix.indexrelid JOIN pg_am am ON am.oid = i.relam CROSS JOIN LATERAL generate_series(1, ix.indnatts) AS k(ord) LEFT JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = ix.indkey[k.ord - 1] AND ix.indkey[k.ord - 1] > 0 WHERE n.nspname = $1 AND t.relname = $2 ORDER BY i.relname, k.ord`

func (db *Postgres) GetIndexes(database, table string) ([][]string, error) {
	conn, schema, name, err := db.tableConn(database, table)
	if err != nil {
		return nil, err
	}
	return queryStrings(conn, pgIndexesQuery, schema, name)
}

func (db *Postgres) GetRecords(ctx context.Context, database, table, where, sort string, offset, limit int) (records [][]string, totalRecords int, queryString string, err error) {
	conn, schema, name, err := db.tableConn(database, table)
	if err != nil {
		return nil, 0, "", err
	}
	formattedTableName, err := db.formatTableName(table)
	if err != nil {
		return nil, 0, "", err
	}

	// limit/offset without an order can repeat or skip rows between pages
	if sort == "" {
		if pk, pkErr := queryStrings(conn, pgPrimaryKeyQuery, schema, name); pkErr == nil {
			var cols []string
			for _, row := range pk[1:] {
				cols = append(cols, pgQuoteIdent(row[0]))
			}
			sort = strings.Join(cols, ", ")
		}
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

	records, err = pgPoolTextRows(ctx, conn, queryString, limit, offset)
	if err != nil {
		return nil, 0, queryString, err
	}

	// Replace the limit and offset with actual values in the query string
	queryString = strings.Replace(queryString, "$1", strconv.Itoa(limit), 1)
	queryString = strings.Replace(queryString, "$2", strconv.Itoa(offset), 1)

	// an exact count scans the whole table on every page
	if where == "" {
		var estimate int64
		if err := conn.QueryRowContext(ctx, pgRowEstimateQuery, schema, name).Scan(&estimate); err == nil && estimate >= pgCountEstimateThreshold {
			return records, -int(estimate), queryString, nil
		}
	}

	countQuery := "SELECT COUNT(*) FROM "
	countQuery += formattedTableName

	if where != "" {
		// #nosec G202 -- the filter is the user's own WHERE clause, typed in the grid
		countQuery += fmt.Sprintf(" %s", where)
	}

	countRow := conn.QueryRowContext(ctx, countQuery)

	if err := countRow.Scan(&totalRecords); err != nil {
		return records, 0, queryString, err
	}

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
		var err error
		results, err = pgTextRows(ctx, conn, limit, query, pgx.QueryExecModeSimpleProtocol)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	return results, len(results) - 1, nil
}

// one pinned connection: begin/set/temp tables hold across runs, and a failed transaction cannot poison pooled queries
func (db *Postgres) sessionConn(ctx context.Context) (*sql.Conn, error) {
	db.mu.Lock()
	defer db.mu.Unlock()

	if db.session != nil && time.Since(db.sessionUsed) > pgSessionIdleCheck {
		// its own deadline: a canceled statement must not make a live session look dead
		pingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pgSessionIdleCheck)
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
		if db.stmtTimeout > 0 {
			// on this connection only, and after connecting: poolers reject startup parameters they do not know
			set := fmt.Sprintf("SET statement_timeout = %d", db.stmtTimeout.Milliseconds())
			if _, err := conn.ExecContext(ctx, set, pgx.QueryExecModeSimpleProtocol); err != nil {
				_ = conn.Close()
				return nil, err
			}
		}
		db.session = conn
		_ = conn.Raw(func(dc any) error {
			if c, ok := dc.(*stdlib.Conn); ok {
				db.sessionPg.Store(c.Conn().PgConn())
			}
			return nil
		})
	}
	db.sessionUsed = time.Now()
	return db.session, nil
}

func (db *Postgres) dropSessionLocked() (lostTransaction bool) {
	status := db.txStatus.Swap(0)
	lostTransaction = status == 'T' || status == 'E'
	if db.session != nil {
		_ = db.session.Close()
	}
	db.session = nil
	return lostTransaction
}

// ErrBadConn means the statement was never sent, so one retry on a fresh session is safe
func (db *Postgres) withSession(ctx context.Context, fn func(*sql.Conn) error) error {
	for attempt := 0; ; attempt++ {
		conn, err := db.sessionConn(ctx)
		if err != nil {
			return err
		}
		db.noticeMu.Lock()
		db.notices = nil
		db.noticeMu.Unlock()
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

func (db *Postgres) Explain(ctx context.Context, query string, analyze bool) (plan []string, err error) {
	explain := "EXPLAIN "
	if analyze {
		explain = "EXPLAIN (ANALYZE, BUFFERS) "
	}
	err = db.withSession(ctx, func(conn *sql.Conn) error {
		// a savepoint, not ROLLBACK, when the user has a transaction open: their work must survive
		begin, undo := "BEGIN", "ROLLBACK"
		if status := connTxStatus(conn); status == 'T' || status == 'E' {
			begin = "SAVEPOINT cellar_explain"
			undo = "ROLLBACK TO SAVEPOINT cellar_explain; RELEASE SAVEPOINT cellar_explain"
		}
		if _, err := conn.ExecContext(ctx, begin, pgx.QueryExecModeSimpleProtocol); err != nil {
			return err
		}
		var runErr error
		plan, runErr = pgPlanLines(ctx, conn, explain+query)
		// esc cancels ctx, and the undo has to run all the same
		undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pgCancelGrace)
		defer cancel()
		if _, err := conn.ExecContext(undoCtx, undo, pgx.QueryExecModeSimpleProtocol); err != nil {
			return errors.Join(runErr, err)
		}
		return runErr
	})
	return plan, err
}

func pgPlanLines(ctx context.Context, conn *sql.Conn, explain string) ([]string, error) {
	rows, err := conn.QueryContext(ctx, explain, pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	return lines, rows.Err()
}

// the editor session only: a browse load on the pool is not the statement the user ran
func (db *Postgres) onNotice(pc *pgconn.PgConn, n *pgconn.Notice) {
	if pc != db.sessionPg.Load() {
		return
	}
	db.noticeMu.Lock()
	defer db.noticeMu.Unlock()
	switch {
	case len(db.notices) > pgMaxNotices:
		return
	case len(db.notices) == pgMaxNotices:
		db.notices = append(db.notices, "(more notices followed, not kept)")
		return
	}
	text := n.Severity + ": " + n.Message
	if n.Detail != "" {
		text += "\nDETAIL: " + n.Detail
	}
	if n.Hint != "" {
		text += "\nHINT: " + n.Hint
	}
	db.notices = append(db.notices, text)
}

func (db *Postgres) Notices() []string {
	db.noticeMu.Lock()
	defer db.noticeMu.Unlock()
	return slices.Clone(db.notices)
}

func connTxStatus(conn *sql.Conn) byte {
	var status byte
	_ = conn.Raw(func(dc any) error {
		if c, ok := dc.(*stdlib.Conn); ok {
			status = c.Conn().PgConn().TxStatus()
		}
		return nil
	})
	return status
}

func (db *Postgres) recordTxStatus(conn *sql.Conn) {
	db.txStatus.Store(int32(connTxStatus(conn)))
}

func (db *Postgres) TxStatus() string {
	switch db.txStatus.Load() {
	case 'T':
		return "open"
	case 'E':
		return "failed"
	}
	return ""
}

// rows as the text postgres itself wrote, read below database/sql: it hands dates, timestamps and floats back as go
// values, which print as RFC3339 in this machine's time zone and in go float notation
func pgTextRows(ctx context.Context, conn *sql.Conn, limit int, query string, args ...any) ([][]string, error) {
	var results [][]string
	native := false
	err := conn.Raw(func(dc any) error {
		c, ok := dc.(*stdlib.Conn)
		if !ok {
			return nil
		}
		native = true
		// ErrBadConn only while the statement has not left, as stdlib reports it: the session retries on it
		if c.Conn().IsClosed() {
			return driver.ErrBadConn
		}
		rows, err := c.Conn().Query(ctx, query, args...)
		if err != nil {
			if pgconn.SafeToRetry(err) {
				return driver.ErrBadConn
			}
			return err
		}
		defer rows.Close()

		fields := rows.FieldDescriptions()
		header := make([]string, len(fields))
		for i, f := range fields {
			header[i] = f.Name
		}
		results = [][]string{header}
		for rows.Next() {
			results = append(results, pgTextCells(rows.RawValues(), fields))
			if limit > 0 && len(results) > limit+1 {
				break
			}
		}
		return rows.Err()
	})
	if native || err != nil {
		return results, err
	}

	// an injected pool is not pgx
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	results = [][]string{columns}
	for rows.Next() {
		row, err := scanCells(rows, len(columns))
		if err != nil {
			return nil, err
		}
		results = append(results, row)
		if limit > 0 && len(results) > limit+1 {
			break
		}
	}
	return results, rows.Err()
}

// one retry, as database/sql gives its own queries: ErrBadConn means the statement never left
func pgPoolTextRows(ctx context.Context, pool *sql.DB, query string, args ...any) (rows [][]string, err error) {
	for attempt := 0; attempt < 2; attempt++ {
		var conn *sql.Conn
		if conn, err = pool.Conn(ctx); err != nil {
			return nil, err
		}
		rows, err = pgTextRows(ctx, conn, 0, query, args...)
		_ = conn.Close()
		if !errors.Is(err, driver.ErrBadConn) {
			break
		}
	}
	return rows, err
}

func pgTextCells(raw [][]byte, fields []pgconn.FieldDescription) []string {
	row := make([]string, len(raw))
	for i, v := range raw {
		switch {
		case v == nil:
			row[i] = "NULL&"
		case len(v) == 0, fields[i].DataTypeOID == pgtype.ByteaOID && string(v) == `\x`:
			row[i] = "EMPTY&"
		case fields[i].DataTypeOID == pgtype.BoolOID:
			row[i] = strconv.FormatBool(v[0] == 't')
		default:
			row[i] = string(v)
		}
	}
	return row
}

// reltuples is -1 until the table is first analyzed, which falls through to an exact count
const pgRowEstimateQuery = `SELECT c.reltuples::bigint FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2`

// key columns in index order, so a composite key comes back as declared
const pgPrimaryKeyQuery = `SELECT a.attname AS column_name FROM pg_index i JOIN pg_class c ON c.oid = i.indrelid JOIN pg_namespace n ON n.oid = c.relnamespace CROSS JOIN LATERAL generate_series(1, i.indnkeyatts) AS k(ord) JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = i.indkey[k.ord - 1] WHERE n.nspname = $1 AND c.relname = $2 AND i.indisprimary ORDER BY k.ord`

func (db *Postgres) GetPrimaryKeyColumnNames(database, table string) ([]string, error) {
	conn, schema, name, err := db.tableConn(database, table)
	if err != nil {
		return nil, err
	}
	rows, err := queryStrings(conn, pgPrimaryKeyQuery, schema, name)
	if err != nil {
		logger.Error("GetPrimaryKeyColumnNames", map[string]any{"error": err.Error()})
		return nil, err
	}
	var columns []string
	for _, row := range rows[1:] {
		columns = append(columns, row[0])
	}
	return columns, nil
}

func (db *Postgres) SetProvider(provider string) {
	db.Provider = provider
}

func (db *Postgres) GetProvider() string {
	return db.Provider
}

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
	schema, name, err := splitTableRef(table)
	if err != nil {
		return "", err
	}
	return pgQuoteIdent(schema) + "." + pgQuoteIdent(name), nil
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

// the signature is the name: overloads share one, and oidvectortypes spells it the same in the list and the lookup.
// system schemas and extension members are left out: they run to thousands and would bury every tree filter
const pgRoutinesQuery = `SELECT n.nspname, p.proname || '(' || oidvectortypes(p.proargtypes) || ')' FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE strpos($1, p.prokind::text) > 0 AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e') ORDER BY 1, 2`

const pgRoutineDefinitionQuery = `SELECT pg_get_functiondef(p.oid) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = $1 AND p.proname || '(' || oidvectortypes(p.proargtypes) || ')' = $2`

func (db *Postgres) routines(database, kinds string) (map[string][]string, error) {
	if database == "" {
		return nil, errors.New("database name is required")
	}
	conn, err := db.connectionFor(database)
	if err != nil {
		return nil, err
	}
	rows, err := queryStrings(conn, pgRoutinesQuery, kinds)
	if err != nil {
		return nil, err
	}
	routines := make(map[string][]string)
	for _, row := range rows[1:] {
		routines[row[0]] = append(routines[row[0]], row[1])
	}
	return routines, nil
}

func (db *Postgres) routineDefinition(database, ref string) (string, error) {
	conn, schema, signature, err := db.tableConn(database, ref)
	if err != nil {
		return "", err
	}
	var definition string
	err = conn.QueryRow(pgRoutineDefinitionQuery, schema, signature).Scan(&definition)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%s not found", ref)
	}
	return strings.TrimSpace(definition), err
}

// plain and window functions; an aggregate has no body to show
func (db *Postgres) GetFunctions(database string) (map[string][]string, error) {
	return db.routines(database, "fw")
}

func (db *Postgres) GetProcedures(database string) (map[string][]string, error) {
	return db.routines(database, "p")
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
	return true
}

func (db *Postgres) UseSchemas() bool {
	return true
}

func (db *Postgres) GetFunctionDefinition(database string, name string) (string, error) {
	return db.routineDefinition(database, name)
}

func (db *Postgres) GetProcedureDefinition(database string, name string) (string, error) {
	return db.routineDefinition(database, name)
}

func (db *Postgres) GetViewDefinition(database string, name string) (string, error) {
	if name == "" {
		return "", errors.New("view name is required")
	}
	conn, viewSchema, viewName, err := db.tableConn(database, name)
	if err != nil {
		return "", err
	}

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
	conn, tableSchema, tableName, err := db.tableConn(database, table)
	if err != nil {
		return "", err
	}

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
