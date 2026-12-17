# cellar

A keyboard-driven terminal client for SQL databases — schema browser, results grid, and SQL editor in one Bubble Tea app. It speaks MySQL, PostgreSQL, and SQLite, and tunnels through SSH bastions natively, including ProxyCommand setups like AWS SSM.

<!-- screenshots: drop images here once captured -->
<!-- ![browse](images/browse.png) -->
<!-- ![editor](images/editor.png) -->

## Why

I wanted a single TUI where I could open a connection, walk the schema, page through a table, inspect an index, and run a quick query — without juggling a GUI client and an SSH config. cellar is that: everything lives in one window, the whole thing is keyboard-first, and the SSH tunnel is built in so reaching a database behind a bastion is just part of the connection.

## Requirements

Go 1.25 or newer to build from source. No other runtime dependencies — it's a single static binary.

For the full keybinding experience (`ctrl+enter` to run, `ctrl+]`/`ctrl+[` and `ctrl+1..9` for tabs) you want a terminal that speaks the kitty keyboard protocol: WezTerm, kitty, Ghostty, Alacritty, iTerm2, foot, and friends. On anything older the app still works — those chords have legacy fallbacks (`ctrl+r` runs, `ctrl+pgup/pgdn` switches tabs). Compact keyboards are first-class: nothing requires function keys, Home/End, or PgUp/PgDn — `g`/`G`, `n`/`p`, and `ctrl+a`/`ctrl+e` cover all of it.

## Install

Clone and build with the Makefile, which drops the `cellar` binary into `~/.local/bin`:

```bash
git clone <your-repo-url> cellar
cd cellar
make install
```

`make install-dev` builds a version tagged with the current commit (handy while hacking), and `make build` just produces `./cellar` without installing. Override the install location with `PREFIX=/somewhere/bin make install`.

## Connections

First run lands you on the connection list. Press `a` to add one. A connection is a name plus a database URL:

```
mysql://user:pass@host:3306/dbname
postgres://user:pass@host:5432/dbname
sqlite:///absolute/path/to/file.db
```

For SQLite, a bare filesystem path works too — the URL form just saves you setting the provider by hand.

Connections are saved to `~/.config/cellar/config.toml`. Mark a connection read-only in the form and cellar refuses every write for it — any non-SELECT query gets blocked before it reaches the wire. The server enforces it too: every connection cellar opens defaults to read-only transactions (Postgres, MySQL and MariaDB), so a write hiding inside a function call still fails. If a MySQL proxy in between refuses that setting, cellar still connects and tells you in the status line that only its own statement check is in force. Treat both as a seatbelt against accidents; if you need a hard guarantee, connect with a role that only has read grants.

A connect that goes nowhere gives up after 10 seconds instead of hanging (set `connect_timeout` in a Postgres URL or `timeout` in a MySQL one to change that), and `esc` cancels one in progress.

Once the list grows past a screenful it scrolls, and `/` filters it live by name or host — the same muscle memory as filtering the schema tree. `K`/`J` reorder entries, `t` test-connects, `D` duplicates. Names are unique: the form won't save a second connection under a name that's taken, because the name is also what a connection's saved queries, buffers and history hang off.

On Postgres you can set a default schema (the form's `Schema` field, or `--schema` on the CLI). When set, cellar auto-expands that schema and drops the cursor on it when you connect, so you land in its tables instead of `hdb_catalog`/`information_schema`. It doesn't hide the other schemas — they're still there, just collapsed.

### Adding connections from the command line

If your URLs come from somewhere else — a Vault cred script, an `.envrc`, whatever — you can push them into cellar without the form:

```bash
cellar --add-connection --name "orders-prod" --url "mysql://user:pass@host:3306/orders" --read-only
```

It upserts by name (re-running replaces the entry instead of duplicating it), so it's safe to call from a script that refreshes short-lived credentials. The provider is inferred from the URL scheme; pass `--provider` to override. Add `--schema public` to set a Postgres default schema, drop `--read-only` for a writable connection, and `--config` to target a non-default config file. The whole thing writes to `~/.config/cellar/config.toml` and exits without opening the TUI.

### Vault-resolved credentials

If your database creds are short-lived — generated on demand by a Vault script, say — you don't have to keep re-importing a fresh URL. Give the connection a `Vault Command` (the last field in the add/edit form, or `--vault-command` on the CLI) and cellar runs that command every time you connect, reads its stdout, and dials whatever URL it prints. The command owns credential generation; cellar just asks for a URL when it needs one.

```bash
cellar --add-connection --name "orders-prod" \
  --vault-command "bash /path/to/creds.sh url orders" --read-only
```

The command runs to completion before the dial, so it can log into Vault, mint a lease, and print `mysql://user:pass@host:3306/orders`. The scheme of the URL it prints picks the driver, so the same setup works for a Postgres URL. Only the command string is written to `config.toml` — the resolved credentials live in memory for that session and never touch disk, which is the whole point over baking a temporary URL into the config. If the command fails or prints nothing, the connect is aborted and its stderr comes back as the error, so you can see what Vault complained about. cellar runs the command directly (no shell): it splits on whitespace and keeps single- or double-quoted arguments together, but pipes, `$VARS`, and `~` are not expanded. Make sure whatever env the command needs — Vault address, login token, etc. — is present in the shell you launch cellar from.

It doesn't have to be Vault: any CLI that prints a URL works. For a Neon database, `neonctl connection-string` prints the direct (non-pooled) host with the role's password, so the connection keeps no password in `config.toml`:

```bash
cellar --add-connection --name "my-neon-db" --provider postgres --read-only \
  --vault-command "neonctl connection-string --project-id <project id>"
```

You pay for it on every connect: cellar waits for `neonctl` to call the Neon API before it dials.

### SSH tunneling

Toggle SSH in the add/edit form (`ctrl+s`) and fill in the bastion host, port, user, and either a private key or a password. cellar forwards the database connection through that bastion for the life of the session. For hosts you only reach through a wrapper — AWS SSM, for example — put the full command in the proxy-command field and cellar runs it instead of dialing directly. Passphrases and passwords are kept in memory only and never written to the config file.

Postgres connections ride the SSH session directly, with no local port in between. The driver still sees the real database hostname, so `sslmode=verify-full` and hosts that route on the TLS server name work through a bastion exactly as they do on a direct connection. MySQL goes through a loopback port forward. Either way cellar sends SSH keepalives and quietly redials a bastion session that dropped, so a laptop sleep or a flaky network costs you a reconnect, not the session.

### Postgres

Postgres URLs take the usual libpq parameters: `sslmode`, `sslrootcert`, `connect_timeout`, `options`, `channel_binding`, and so on. A `~/.pgpass` file and the `PG*` environment variables are honored for anything the URL leaves out. If neither the URL nor `PGSSLMODE` picks an `sslmode`, cellar requires TLS, so a local server without it needs `sslmode=disable` spelled out. Whatever you connect with applies to every database on that server, so expanding another database in the tree uses the same TLS settings.

The SQL editor keeps one connection of its own for the whole session. `BEGIN` in one run and `COMMIT` in a later one do what you expect, `SET` and temp tables stick, and the editor header shows `TXN` while a transaction is open (`TXN FAILED` once a statement in it has errored), as does the status bar on the browse screen. Browsing and the inspector use separate connections, so a half-finished transaction never gets in their way. If the editor's connection drops while idle, the next statement reopens it; if a transaction went down with it, cellar says so and does not run the statement, since it would otherwise commit on its own.

You don't have to type the ending either: `alt+c` commits and `alt+r` rolls back whatever transaction the editor has open, and `:commit` / `:rollback` do the same from the command palette. Committing a transaction that already hit an error rolls it back, which is all Postgres will do with it, and cellar tells you so. `StatementTimeout` (seconds, under `[application]`, `0` for off) puts a ceiling on how long an editor statement may run. It's set on the editor's connection when that opens, so browsing and the inspector never get cut short, a change takes hold on the next connect, and a `SET statement_timeout` of your own still wins for the session.

To see how Postgres will run a statement, put the cursor in it and press `alt+e`: the plan opens full screen, where it scrolls, `y` copies it and `esc` goes back to the editor with the same plan in the results grid. `alt+a` is the `EXPLAIN (ANALYZE, BUFFERS)` version, with real row counts, timings and buffer hits. That one runs the statement, so cellar rolls it back afterwards and an `UPDATE` or `DELETE` you analyze changes nothing. If you already have a transaction open, only the analyzed statement is undone and your transaction stays as it was. A rollback can't take back everything, though: sequences keep the values they handed out, and the statement holds its locks while it runs. `:explain` and `:explain analyze` do the same from the command palette. On a read-only connection a statement that writes is refused before it's sent, plan or not.

Postgres often has more to say than the result: a `RAISE NOTICE` from a function, the `skipping` note of a `DROP ... IF EXISTS`, the progress lines of `VACUUM VERBOSE`. The status line under the editor shows the first of them next to the row count and how long the statement took, and `alt+n` (or `:notices`) opens the whole list full screen, where `y` copies it. It works while a statement is still running too, so a long `DO` block can tell you where it is. Only what your own statements raise is kept; browsing a table never adds to it.

Cells show the text Postgres itself writes, the same as `psql`: a `timestamptz` in the session's time zone (a `SET TIME ZONE` in the editor changes what you see), dates without a clock time, floats without Go's `1e+06`.

One catch: all of that assumes cellar is talking to Postgres itself. Behind a transaction-mode pooler (PgBouncer, or Neon's `-pooler` host) the server side of the connection gets handed to another client between statements, so `SET` and temp tables only last until the current transaction ends. `BEGIN` ... `COMMIT` across runs still works. If you lean on session state, point cellar at the direct host; on Neon that's the same hostname without `-pooler`.

Very large tables show an estimated row count (`rows 1-100 of ~48210000`) instead of counting every row on each page. Filtered views and smaller tables are counted exactly. An unsorted table pages in primary-key order so rows never repeat or go missing between pages.

Neon works with the connection string from its console as is, `channel_binding=require` included. Use the direct host rather than the `-pooler` one: the pooler runs in transaction mode, which drops the session state the editor relies on. If the project has an IP allowlist, go through an allowlisted bastion with the SSH option.

### MySQL and MariaDB

The SQL editor keeps one connection of its own here too. A `BEGIN` in one run and its `ROLLBACK` in a later one talk to the same session, `SET @x`, `USE` and temp tables stick, and browsing never borrows that connection. The editor header shows `TXN` while a transaction is open, and `alt+c` / `alt+r` end it. MySQL doesn't tell the client whether a transaction is open, so cellar reads it off what you ran: `BEGIN` or `START TRANSACTION` opens one, `COMMIT` or `ROLLBACK` closes it, and `SET autocommit = 0` counts as open until you turn it back on. A statement that commits on its own (a `CREATE TABLE`, say) leaves the badge up until your next `COMMIT`; cellar would rather show a transaction that's gone than miss one that's there.

Canceling a running statement with `esc` closes its connection, which is how MySQL clients cancel, and that takes an open transaction with it. If the editor's connection is lost while a transaction was open, the next statement is refused with a message instead of running on a fresh connection, where it would commit on its own.

## Using it

`enter` on a connection opens the browser: schema tree on the left, results grid on the right. Tables show as `•`, views as `◇`, each in their own group. Pick one to load its first page, then page, scroll, sort, and filter from the grid. Press `i` on anything — a tree node or the open table — and a floating inspector pops up with its columns, indexes, foreign keys, and full DDL (or the view's definition), each a tab, `y` to copy the lot. That inspector is the fastest way to answer "what's actually on this table" without leaving your spot.

On Postgres a schema also lists its functions and procedures (`ƒ`), each group under the tables. They show by signature, `add(integer, integer)`, so overloads sit side by side. `enter` or `i` on one opens its source in the inspector, ready to copy with `y`. Only your own show up: what lives in `pg_catalog` or came with an extension stays out, so a tree filter doesn't drown in system functions. Aggregates are left out too, since they have no body to read.

Press `e` for the SQL editor. It keeps the schema tree beside you as a sidebar (`ctrl+b` hides it; `tab` cycles sidebar → editor → results, `shift+tab` cycles backwards, and `enter` on a table in the sidebar types its name into your query, quoted if the dialect needs it). `ctrl+enter` runs the statement under the cursor (park the cursor at the end of a line that closes with `;` and that's the statement you just finished, not the one below), `ctrl+shift+enter` runs the whole buffer statement by statement. Queries run async — `esc` cancels a slow one instead of you killing the app.

Long cell value clipped in the grid? `v` floats a wrapped, scrollable peek over the grid; `V` opens the full-screen viewer; `w` toggles full-width cells inline. Query results (not table pages) can also flip to a JSON view with `J` or export to CSV/JSON with `x`.

Press `?` or `ctrl+g` anywhere for the full keymap. The essentials:

### Connection list

| Key | Action |
|---|---|
| `enter` | open (in-app browse) |
| `/` | filter list (esc clears) |
| `a` / `e` | add / edit |
| `D` / `d` | duplicate / delete |
| `K` / `J` | move up / down |
| `t` / `r` | test / reload |
| `esc` | cancel a connect in progress |
| `?` / `q` | help / quit |

### Schema tree

| Key | Action |
|---|---|
| `j`/`k`, arrows | navigate |
| `enter`, `→`/`l` | open table/view / expand |
| `←`/`h` | collapse |
| `/` | fuzzy search |
| `i` | inspect (columns / indexes / FKs / DDL) |
| `g` / `G` | top / bottom |
| `tab` | focus grid |

### Results grid

| Key | Action |
|---|---|
| `h`/`l`, `j`/`k` | move column / row |
| `n` / `p` | next / previous page |
| `s` / `/` | sort / filter (WHERE) |
| `i` | inspect the table |
| `enter` / `⌫` | foreign-key jump / back |
| `v` / `V` | peek popup / full cell view |
| `w` / `J` | wide cells / JSON view |
| `d` / `o` | DELETE / INSERT SQL into the editor (review, then run) |
| `x` / `y` | export / copy |
| `esc` | cancel a running load, else back out |

### SQL editor (`e`)

| Key | Action |
|---|---|
| `ctrl+enter` | run statement at cursor (`ctrl+r` legacy fallback) |
| `ctrl+shift+enter` | run all statements |
| `esc` | cancel the running query / dismiss popup / leave |
| `ctrl+b` | toggle schema sidebar |
| `ctrl+x` | zoom the focused pane (tmux-style) — `tab` flips which pane is full |
| `ctrl+t` / `ctrl+w` | new / close query buffer |
| `ctrl+]`/`ctrl+[`, `ctrl+1..9` | switch / jump query buffer |
| `ctrl+space` | completion popup (auto-shows at 2+ chars) |
| `ctrl+n` / `ctrl+p` | engage completion — then `↑`/`↓` move, `tab` accepts |
| `ctrl+/` | toggle comment |
| `ctrl+z` | undo |
| `ctrl+y` | yank the statement under the cursor (same span `ctrl+enter` runs) |
| `ctrl+shift+y` | yank the cursor line only (`alt+y` in legacy terminals) |
| `ctrl+s` / `ctrl+shift+s` | save (names an `untitled` buffer) / save as |
| `ctrl+o` | saved queries + history picker |
| `alt+c` / `alt+r` | commit / roll back the open transaction (Postgres, MySQL) |
| `alt+e` / `alt+a` | query plan of the statement under the cursor / run it for real timings, rolled back (Postgres) |
| `alt+n` | notices the last statement raised (Postgres) |

Query buffers are tabs: each shows as `1:name` in a bar above the editor, named `untitled` until you save it — `ctrl+s` prompts for a name and that name becomes the tab title and the saved-query entry in one step. Buffers, names, and your sidebar preference persist per connection, so disconnecting and coming back restores your workspace exactly.

The completion popup stays out of your way by design: it only auto-appears once you've typed two characters of a word, `esc` dismisses it and it stays dismissed until you move to a different word, and arrow keys keep moving your cursor until you engage the popup with `ctrl+n`/`ctrl+p`. `ctrl+space` summons it on demand — handy right after typing `table.`.

## Config

Everything lives under `[application]` in `~/.config/cellar/config.toml`. The one you're most likely to touch is `QueryRowLimit`: editor SELECTs fetch at most this many rows (default 5000) so a careless `SELECT *` on a big table can't eat your terminal's memory — the status line tells you when a result got capped. Set it to `-1` for unlimited. Table browsing is unaffected; that's paged server-side.

A per-repo `.cellar.toml` in your working directory replaces the global connection list wholesale — useful for project-scoped credentials.

You can read and write `[application]` settings from the CLI without opening the file: `cellar config list` shows everything, `cellar config get QueryRowLimit` reads one, and `cellar config set BackupDir ~/cellar-backups` writes one back (keys are case-insensitive, connections and other settings are preserved).

For everything else there's a command palette: press `:` on the connections screen, the browse screen, or the editor's results pane. It takes `backup [path]`, `import <backup.tar.gz>`, `set <key> <value>`, `get <key>`, `settings`, `commit`, `rollback`, `explain [analyze]`, `notices`, `help`, and `quit` (`q`), with the available commands listed right in the modal. Put double quotes around an argument to keep its spaces as typed (`import "/backups/my  cellar.tar.gz"`). New commands get added to a registry, so features can land there without claiming another keybind.

There's also an in-app settings screen: press `,` on the connections or browse screen. It covers the everyday knobs — `BackupDir`, `DefaultPageSize`, `QueryRowLimit`, `StatementTimeout`, `MaxQueryHistoryPerConnection`, `DisableSidebar` — with `enter` to edit (booleans just toggle), saved straight to the config file and applied live where that makes sense. Deeper settings stay in the TOML; the screen tells you where.

## Backup and restore

`cellar export` archives your whole config dir — connections, saved queries, query buffers, and history — into a timestamped `tar.gz`. It lands in `BackupDir` if you've set one (see above), else the current directory, and you can pass an explicit path instead (`cellar export ~/some/backup.tar.gz`). The same export is one keypress in the app: `x` on the settings screen (`,`). Mind where you put it: the archive contains your connection credentials.

`cellar import <backup.tar.gz>` restores one. It never merges: the archive is unpacked and checked first, then your current config dir is moved aside to `cellar.pre-import-<timestamp>` and the restored one takes its place, so a restore is always reversible and a bad archive leaves your config untouched. Delete the aside copy once you're happy.

## Credits

Inspired by [jorgerojas26/lazysql](https://github.com/jorgerojas26/lazysql). Built on [Bubble Tea](https://github.com/charmbracelet/bubbletea) and [Lip Gloss](https://github.com/charmbracelet/lipgloss).

## License

MIT — see [LICENSE.txt](LICENSE.txt).
