# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

`cellar` is a keyboard-driven terminal SQL client (a Bubble Tea TUI) for MySQL, PostgreSQL, and SQLite, with native SSH-bastion tunneling. Single static Go binary. See `README.md` for the user-facing feature set and full keymap.

## Commands

Go 1.25+. Everything runs through the Makefile or `go` directly.

- Build: `make build` (→ `./cellar`) or `make run` (build + run)
- Install: `make install` (→ `~/.local/bin`, tagged version) / `make install-dev` (dev-`<sha>` marker). `PREFIX=/somewhere make install` to relocate.
- Test all: `make test` (`go test ./...`) — race: `make race`
- Single package: `go test ./drivers` — single test: `go test ./drivers -run TestIsQueryMutation`
- Postgres integration tests: `make test-pg` (`scripts/test-postgres.sh [-i image] [-r pattern]`) starts a throwaway TLS-only server in Docker and runs them. They are skipped in `go test ./...` unless `CELLAR_PG_URL` points at a server whose role has CREATEDB and pg_signal_backend. Run them after any change to `drivers/postgres.go` or the SSH dialer; sqlmock cannot see catalog-query or session bugs. For a hosted server, see "Live run against Neon" below.
- MySQL integration tests: `make test-mysql` (`scripts/test-mysql.sh [-i image] [-r pattern]`, also takes a mariadb image). Skipped unless `CELLAR_MYSQL_URL` is set. Run them after a change to connecting or read-only handling in `drivers/mysql.go`.
- Vet: `make vet`. Lint (CI gate): `golangci-lint run` — config in `.golangci.yml` (v2 format, so golangci-lint v2; safe variant + gosec/sqlclosecheck/rowserrcheck, gosec off for tests). `golangci-lint fmt` fixes import grouping. No lint make target; run the binary directly, or `go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run` without an install.
- CI (`.github/workflows/ci.yml`) runs golangci-lint, `go test -race ./...`, `go build ./...` on PRs and pushes to `main`. The race detector is the only thing that can fail `TestConfig_ReloadAndSettingsDoNotRaceRunningCommands`: `Commands.cfg` is shared between the UI goroutine and command goroutines and every access goes through `cfgMu` (`AppConfig`, `ApplySetting`, `queryRowLimit`, `ReloadConfig`, ...). Add new readers the same way. Releases fire on pushed `vX.Y.Z` tags via goreleaser.

Version is injected at build time via `-ldflags -X main.version=...`; don't hardcode it.

### Live run against Neon

Docker covers stock Postgres. Neon adds what it cannot: hostname routing by TLS server name, `channel_binding=require`, a compute that scales to zero, and a PgBouncer host. Run this after a change to connect, TLS, session or cancel code in `drivers/postgres.go`. The steps use the Neon MCP connector (tool names below); the Neon console has the same steps for a run by hand.

1. Ask the user first and name the project. One answer covers the branch and its deletion: the connector refuses `delete_branch` without the user's say-so.
2. `create_branch` on that project with the smallest compute (`min_cu` and `max_cu` 0.25). Never run against the default branch: the suite creates a database and a `cellar_it` schema.
3. `create_postgres_role` on the branch with default access. It joins `neon_superuser`, which has what the suite needs (create a database, terminate a backend).
4. `get_connection_string` for that role. It returns the `-pooler` host; drop `-pooler` from the hostname for the direct one.
5. Put the URL in a file outside the repo and `source` it (the query string has `&`), then `CELLAR_PG_URL="$URL" go test ./drivers ./helpers -run Integration -count=1 -v`.
6. `delete_branch`, then `list_branches` to confirm only the default is left. The role and its password go with the branch.

Expect every test to pass on the direct host. On the `-pooler` host only `TestPostgresIntegration_SessionReopensAfterDrop` fails, for the reason in the pinned-session bullet under the Postgres driver section.

For the TUI itself, keep the real config out of it: `XDG_CONFIG_HOME=<tmp dir> cellar --add-connection --name neon --url "$URL"`, then start `cellar` under the same variable. A detached tmux session takes keys with `send-keys` and shows the screen with `capture-pane`; send a `;` as `send-keys -H 3b`, because tmux eats a trailing one as its own separator.

## Architecture

Standard Elm architecture (Bubble Tea). Three layers, each its own concern:

1. **UI / state** — `internal/tui/ui`. `Model` (`model.go`) holds all state; `Update` (`update.go`) is a message switch delegating to `handle*Msg` / `handleKeyPress`; per-screen views render from the model. Screens are a `types.Screen` enum (`internal/tui/types`).
2. **Commands** — `internal/tui/commands`. All async/side-effecting work (connect, load tables, run query, persist) is a `tea.Cmd` factory returning a `types.*Msg`. `Commands.DriverFor` is an injectable provider→driver picker so connect-flow tests substitute a stub driver — use it, don't construct drivers inline in command code.
3. **Drivers** — `drivers`. `Driver` interface (`driver.go`) with three implementations: `MySQL`, `Postgres`, `SQLite`. Long-running methods (`GetRecords`, `ExecuteQuery`, `ExecuteDMLStatement`) take a `context.Context` so `esc` can cancel an in-flight query; metadata getters are ctx-less. Provider strings live in `drivers/constants.go` — note `DriverSqlite = "sqlite3"` (not `"sqlite"`). Optional capabilities are separate interfaces the command layer type-asserts for: `ContextDialer` (dial through the SSH client), `ReadOnlySetter` (server-enforced read-only) and `StatementTimeoutSetter` (`statement_timeout` on the editor session only, from `[application] StatementTimeout`); all three must be called before `Connect`. `Explainer` (query plan with nothing kept, Postgres only) and `Noticer` (what the server said beside the last editor statement's result) are called on a connected driver. Whoever holds a driver must `Close()` it.

### Postgres driver (pgx)

`drivers/postgres.go` runs on pgx through its `database/sql` adapter.

- One parsed `pgx.ConnConfig` (`db.cfg`) feeds every pool. Other databases get `configFor(db)`, a copy with only the database name changed, cached in `db.pools`. Never build a DSN by hand: a hand-built one drops the URL's TLS settings and params.
- The SQL editor runs on one pinned `*sql.Conn` (`withSession`), so transactions and `SET` hold across runs. Browse and metadata use the pool. A session found dead is reopened once; if a transaction died with it the statement is refused with `ErrTransactionLost`, never retried in autocommit. The idle ping runs on its own deadline, not the statement's context: a canceled statement must not make a live session look dead.
- The pinned session assumes a direct connection. A transaction-mode pooler (PgBouncer, Neon `-pooler` host) swaps backends between statements: `SET` and temp tables drop outside a transaction, and `TestPostgresIntegration_SessionReopensAfterDrop` fails there. Point `CELLAR_PG_URL` at the direct host.
- `alt+c` / `alt+r` and `:commit` / `:rollback` go through `Commands.EndTransaction`, which sends only those two fixed statements on the session and leaves the results pane alone. A `COMMIT` on a failed transaction is reported as the rollback it is.
- `alt+e` / `alt+a` and `:explain [analyze]` go through `Commands.Explain` to the driver's `Explain` (the `Explainer` capability). It wraps the `EXPLAIN` in `BEGIN` ... `ROLLBACK`, or in a savepoint when the session already has a transaction open, and the undo runs on a context that `esc` cannot cancel. Never send `EXPLAIN ANALYZE` outside that wrap. The plan comes back as a `QueryExecutedMsg` with `Plan` set and opens in the cell viewer (`CellViewPlan`).
- `cfg.OnNotice` keeps the NOTICE / WARNING / INFO lines raised on the editor session only (`sessionPg` tells it from pool connections), capped at `pgMaxNotices` and cleared when the next `withSession` statement starts. The command layer copies them onto `QueryExecutedMsg.Notices` for the status line; `alt+n` / `:notices` read `Notices()` straight from the driver, which is safe from the UI goroutine (own mutex, no I/O).
- Functions and procedures are listed by signature (`name(argtypes)` from `oidvectortypes`), which is what keeps overloads apart and what `GetFunctionDefinition` looks up; `pg_catalog`, `information_schema`, extension members and aggregates are left out. The tree shows them as `kindFunction` / `kindProcedure` nodes in their own groups (`treeExtra` in `flattenTree`, same shape as views) and the inspector shows the source (`InspRoutine`). MySQL and SQLite report `SupportsProgramming() == false`, so `LoadRoutines` returns nothing for them.
- `newPostgresConfig` adds `sslmode=require` when the URL and `PGSSLMODE` are both silent (pgx alone defaults to `prefer`, which falls back to plaintext).
- Editor statements go out in simple protocol; catalog queries use bind parameters in exec mode (no server-side prepared statements).
- Cancel is a server-side cancel request that keeps the connection (`CancelRequestContextWatcherHandler`).
- `GetRecords` returns a negative total for an estimate; `commands.LoadRecords` turns that into `RecordsLoadedMsg.TotalApprox`.
- Browse and editor rows are read as the text Postgres wrote (`pgTextRows`, through `conn.Raw` to the pgx rows), not scanned through `database/sql`: a scan turns dates, timestamps and floats into Go values that print as RFC3339 in the machine's time zone and in Go float notation. Only `bool` is mapped (`true` / `false`). An injected pool (sqlmock) takes the `database/sql` path.
- Grid cells use the `NULL&` / `EMPTY&` sentinels in both browse and editor results (`drivers/scan.go`); `displayCell` maps them for display, `gridCell` also strips control characters.

Message types are defined in `internal/tui/types/messages.go`. Data flow for anything async: keypress → `handleKeyPress` returns a `tea.Cmd` from `Commands` → command runs off the UI goroutine → emits a `types.*Msg` → `Update` routes it to a `handle*Msg` that mutates the model.

### MySQL driver

`drivers/mysql.go` runs on go-sql-driver through `database/sql`.

- The SQL editor runs on one pinned `*sql.Conn` (`withSession`), as on Postgres; browse and metadata use the pool. Before this, the statements of one typed transaction could land on different pool connections.
- The driver does not expose the server's in-transaction flag, so `noteStatement` reads it off the statements the session ran (`TxStatus`, the `TXN` badge, `alt+c` / `alt+r`). It must only ever err towards "open": never add a guess that closes a transaction (implicit commit on DDL), since a transaction believed closed is reopened silently after a lost connection and the next statement autocommits.
- A dead session is reopened and the statement retried only on `driver.ErrBadConn` (never sent). `mysql.ErrInvalidConn` means it may have been sent: the session is dropped and the error returned. With a transaction open either way returns `ErrTransactionLost`.
- Canceling a statement closes its connection (go-sql-driver has no server-side cancel), so `esc` costs the session and any open transaction.
- Read-only connections go through `mysqlReadOnlyConnector` (see "Read-only safety").

### Tab mirror invariant (easy to break)

Both the browse grid and the SQL editor use a "live mirror of the active slice element" pattern:

- `m.Browse` mirrors `m.Tabs[m.TabActive]`
- `m.EditorArea` / `m.EditorContent` / `m.SavedName` / `m.SavedBaseline` mirror `m.QueryTabs[m.QueryTabActive]`

When switching tabs you must sync the live mirror back into the slice **before** loading the new element, and out again after. Editing the mirror without writing it back loses state on the next tab switch. Grep existing tab-switch handlers before touching this.

### Async results must find their owner

Two guards keep a late result from landing in the wrong place. Use them for any new async work:

- **Session**: `Commands.scoped(...)` ties a command to the connection session it was created in; `Commands.NewSession()` (connect start, cancel, disconnect, the start of a connection or SSH test) makes every older command drop its result. The check runs on the worker goroutine, so a result can still be queued behind a disconnect: a handler that writes into browse state must tolerate the reset one. Wrap every factory that touches a driver or per-connection file.
- **Tab**: table loads go through `Model.loadTableCmd`, which tags results with the tab's `LoadID` (rows) or `NavID` (PK/FK) as a `tabMsg`. `handleTabMsg` delivers to the active mirror or the background snapshot, and drops a result no tab is waiting for. Do not call `Cmds.LoadRecords` directly from the UI.

### Persistence

Three independent managers, each owning one directory under `~/.config/cellar/`:

- `internal/state` → `state/<conn>.json` — query buffers (tabs), sidebar pref. Restored per connection.
- `internal/saved` → `saved_queries/<conn>.toml` — named saved queries. Naming a tab (`ctrl+s`) *is* saving a query; the name binds the tab title and the saved entry in one step.
- `internal/history` → `history/<conn>.json` — query history, capped by `history.MaxPerConnection` (set from config at startup).

Config resolution deliberately uses XDG (`$XDG_CONFIG_HOME`, else `~/.config` on **every** platform) — NOT `os.UserConfigDir`, which splits config into `~/Library/Application Support` on macOS. Keep this consistent if you add a new persisted artifact.

### Config

`internal/tui/config`. Global `~/.config/cellar/config.toml`; a per-repo `.cellar.toml` (walked up to git root) replaces the connection list wholesale. `[application]` maps to `models.AppConfig`.

`QueryRowLimit` has non-obvious semantics resolved in `commands.queryRowLimit()`: `0`/unset → default 5000, `-1` → unlimited (mapped to internal `0`). `ExecuteQuery` fetches `limit+1` rows as a truncation probe; `capQueryRows` trims the probe and flags whether the result was capped. Table browsing is paged server-side and ignores this cap.

### Read-only safety

`drivers/validation.go` — `IsQueryMutation` blocks non-SELECT statements for read-only connections **before they reach the wire**. It blanks strings/comments/quoted identifiers first, then word-boundary matches blocked keywords anywhere in the statement (catches `WITH ... (DELETE ...)`, `EXPLAIN ANALYZE DELETE`, etc. — a prefix check is not enough). Utility verbs that double as column names (`load`, `lock`, `copy`) are matched only as the statement's first word. If you add DML paths, route them through this check.

The scan is a guard against accidents, not a boundary: a function call can still write. Read-only connections are also held to it by the server (`ReadOnlySetter`): Postgres runs `SET default_transaction_read_only = on` on every connection, MySQL and MariaDB run `SET SESSION TRANSACTION READ ONLY` through a wrapping connector (`mysqlReadOnlyConnector`). The scan blocks the statements that would switch either back. On MySQL a server or proxy that answers the `SET` with an error keeps the connection and records it (`ReadOnlyErr`, shown in the status line after connect); only a broken connection fails the connect. Never make that refusal fatal without a live check against the proxies in use.

## Gotchas

- **Imports are `charm.land/...` vanity paths, not `github.com/charmbracelet/...`** for bubbletea/bubbles/lipgloss v2. Match existing imports; the github paths are a different (older) module.
- Comments referencing "the tview app" are legacy: `config.toml` is kept byte-compatible with a former tview-based writer (e.g. never persisting SSH port `"22"`). The current code is Bubble Tea only — treat those comments as config-compat notes, not live code.
- SSH has two shapes in `helpers.Tunnel`: an in-process dialer (`OpenSSHDialer`, used by drivers implementing `ContextDialer`, keeps the real hostname for TLS and SNI) and a loopback port forward with a rewritten URL (`OpenTunnelForURL`, everything else). Both redial a dropped bastion session in `Tunnel.DialContext`.
- UI-built SQL must quote identifiers with `Model.quoteIdent` / `quotedTable`; bare names break on mixed-case and reserved-word columns.
- `EditorContent` lags the text box while the editor is on screen or under a modal opened over it. `Model.editorLive()` says when `EditorArea` is the truth; anything that persists or appends to the buffer goes through `syncActiveQueryTab` or checks it first.
- Changing the browse table (`openTable`, `navigateTable`) clears `Rows` and `Columns` before the load: row actions must never see one table's rows under another's name.
- `commands.CancelRunningQuery` cancels every running query (a set, not one slot), since loads in two tabs run at once.
- Grid mouse hit-testing (`mouse.go`) must use the same column widths and row window as `renderGridLines`; change them together.
- Persisted files are written with `helpers.WriteFileAtomic` (temp file + rename, 0600), never `os.WriteFile` or `os.Create`.
- The kitty keyboard protocol drives the good keybindings (`ctrl+enter`, `ctrl+]`/`ctrl+[`); everything has a legacy fallback (`ctrl+r`, `ctrl+pgup/pgdn`). Don't add a chord without a fallback.
