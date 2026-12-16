package commands

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bearded-giant/cellar/drivers"
	"github.com/bearded-giant/cellar/internal/tui/types"
	"github.com/bearded-giant/cellar/models"
)

// stubDriver records the URL passed to Connect/TestConnection. It satisfies the
// full drivers.Driver interface; only the connect-path methods carry behavior.
type stubDriver struct {
	provider     string
	connectedURL string
	connectErr   error

	databases    []string
	tables       map[string][]string
	useSchemas   bool
	records      [][]string
	recordsTotal int
	recordsErr   error
	lastGetArgs  []string // db, table, where, sort for the last GetRecords

	queryRows  [][]string
	queryTotal int
	queryErr   error
	dmlInfo    string
	dmlErr     error
	ranQuery   string // last ExecuteQuery arg
	ranDML     string // last ExecuteDMLStatement arg

	views   map[string][]string
	viewDef string
	ddl     string

	closed      int
	readOnly    *bool // set once SetReadOnly is called
	stmtTimeout time.Duration
}

func (s *stubDriver) SetStatementTimeout(d time.Duration) { s.stmtTimeout = d }

func (s *stubDriver) SetReadOnly(readOnly bool) { s.readOnly = &readOnly }

func (s *stubDriver) Close() error {
	s.closed++
	return nil
}

func (s *stubDriver) Connect(urlstr string) error {
	s.connectedURL = urlstr
	return s.connectErr
}

func (s *stubDriver) TestConnection(urlstr string) error {
	s.connectedURL = urlstr
	return s.connectErr
}

func (s *stubDriver) GetProvider() string         { return s.provider }
func (s *stubDriver) SetProvider(provider string) { s.provider = provider }

func (s *stubDriver) GetDatabases() ([]string, error)                    { return s.databases, nil }
func (s *stubDriver) GetTables(string) (map[string][]string, error)      { return s.tables, nil }
func (s *stubDriver) GetTableColumns(string, string) ([][]string, error) { return nil, nil }
func (s *stubDriver) GetConstraints(string, string) ([][]string, error)  { return nil, nil }
func (s *stubDriver) GetForeignKeys(string, string) ([][]string, error)  { return nil, nil }
func (s *stubDriver) GetIndexes(string, string) ([][]string, error)      { return nil, nil }
func (s *stubDriver) GetRecords(_ context.Context, db, table, where, sort string, _, _ int) ([][]string, int, string, error) {
	s.lastGetArgs = []string{db, table, where, sort}
	return s.records, s.recordsTotal, "", s.recordsErr
}
func (s *stubDriver) ExecuteDMLStatement(_ context.Context, q string) (string, error) {
	s.ranDML = q
	return s.dmlInfo, s.dmlErr
}

func (s *stubDriver) ExecuteQuery(_ context.Context, q string, _ int) ([][]string, int, error) {
	s.ranQuery = q
	return s.queryRows, s.queryTotal, s.queryErr
}
func (s *stubDriver) GetPrimaryKeyColumnNames(string, string) ([]string, error) { return nil, nil }
func (s *stubDriver) SupportsProgramming() bool                                 { return false }
func (s *stubDriver) UseSchemas() bool                                          { return s.useSchemas }
func (s *stubDriver) GetFunctions(string) (map[string][]string, error)          { return nil, nil }
func (s *stubDriver) GetProcedures(string) (map[string][]string, error)         { return nil, nil }
func (s *stubDriver) GetViews(string) (map[string][]string, error)              { return s.views, nil }
func (s *stubDriver) GetFunctionDefinition(string, string) (string, error)      { return "", nil }
func (s *stubDriver) GetProcedureDefinition(string, string) (string, error)     { return "", nil }
func (s *stubDriver) GetViewDefinition(string, string) (string, error)          { return s.viewDef, nil }
func (s *stubDriver) GetTableDDL(string, string) (string, error)                { return s.ddl, nil }
func (s *stubDriver) FormatArg(arg any, _ models.CellValueType) any             { return arg }
func (s *stubDriver) FormatArgForQueryString(any) string                        { return "" }
func (s *stubDriver) FormatReference(reference string) string                   { return reference }
func (s *stubDriver) FormatPlaceholder(int) string                              { return "" }

func TestConnect_NonSSHPassesURLToDriver(t *testing.T) {
	stub := &stubDriver{}
	c := &Commands{
		DriverFor: func(string) drivers.Driver { return stub },
	}

	conn := models.Connection{
		Name:     "plain",
		URL:      "mysql://root:pw@127.0.0.1:3306/app",
		Provider: drivers.DriverMySQL,
		UseSSH:   false,
	}

	msg := c.Connect(conn)()
	connected, ok := msg.(types.ConnectedMsg)
	if !ok {
		t.Fatalf("expected ConnectedMsg, got %T", msg)
	}
	if connected.Err != nil {
		t.Fatalf("unexpected error: %v", connected.Err)
	}
	if stub.connectedURL != conn.URL {
		t.Errorf("driver received URL %q, want %q (untunneled passthrough)", stub.connectedURL, conn.URL)
	}
	if connected.URL != conn.URL {
		t.Errorf("ConnectedMsg.URL = %q, want %q", connected.URL, conn.URL)
	}
	if connected.Driver != stub {
		t.Error("ConnectedMsg.Driver should carry the live driver for in-app browse")
	}
}

func TestConnect_StubDriverErrorPropagates(t *testing.T) {
	stub := &stubDriver{connectErr: errStub}
	c := &Commands{DriverFor: func(string) drivers.Driver { return stub }}

	conn := models.Connection{URL: "mysql://h/db", Provider: drivers.DriverMySQL}
	msg := c.Connect(conn)()
	connected := msg.(types.ConnectedMsg)
	if connected.Err != errStub {
		t.Errorf("Err = %v, want errStub", connected.Err)
	}
	if stub.closed != 1 {
		t.Errorf("a failed connect must close the driver, closed = %d", stub.closed)
	}
}

func TestTestConnection_ClosesDriver(t *testing.T) {
	stub := &stubDriver{}
	c := &Commands{DriverFor: func(string) drivers.Driver { return stub }}

	msg := c.TestConnection(models.Connection{URL: "mysql://h/db", Provider: drivers.DriverMySQL})()
	if res := msg.(types.TestResultMsg); !res.Success {
		t.Fatalf("test connection failed: %v", res.Err)
	}
	if stub.closed != 1 {
		t.Errorf("test connection must not leave the pool open, closed = %d", stub.closed)
	}
}

func TestConnect_UnsupportedProvider(t *testing.T) {
	c := &Commands{DriverFor: func(string) drivers.Driver { return nil }}
	conn := models.Connection{URL: "x://y", Provider: "bogus"}
	msg := c.Connect(conn)()
	connected := msg.(types.ConnectedMsg)
	if connected.Err == nil {
		t.Fatal("expected error for unsupported provider")
	}
}

func TestOpenDial_NonSSHSkipsTunnel(t *testing.T) {
	c := &Commands{}
	conn := models.Connection{
		URL:      "postgres://u:p@db:5432/app",
		Provider: drivers.DriverPostgres,
		UseSSH:   false,
	}
	url, tunnel, err := c.openDial(context.Background(), conn, conn.URL, conn.Provider, &stubDriver{})
	if err != nil {
		t.Fatalf("openDial error: %v", err)
	}
	if tunnel != nil {
		t.Error("tunnel should be nil for a non-SSH connection")
	}
	if url != conn.URL {
		t.Errorf("url = %q, want %q (unmodified)", url, conn.URL)
	}
}

func TestOpenDial_SQLiteNeverTunnels(t *testing.T) {
	c := &Commands{}
	conn := models.Connection{
		URL:      "sqlite:///tmp/app.db",
		Provider: drivers.DriverSqlite,
		UseSSH:   true, // even with UseSSH, SQLite has no host to tunnel
		SSHHost:  "bastion",
		SSHUser:  "deploy",
	}
	url, tunnel, err := c.openDial(context.Background(), conn, conn.URL, conn.Provider, &stubDriver{})
	if err != nil {
		t.Fatalf("openDial error: %v", err)
	}
	if tunnel != nil {
		t.Error("SQLite must never tunnel even when UseSSH is set")
	}
	if url != conn.URL {
		t.Errorf("url = %q, want %q (unmodified)", url, conn.URL)
	}
}

func TestSSHConfigFromConnection(t *testing.T) {
	t.Run("port parsed string to int", func(t *testing.T) {
		cfg, err := sshConfigFromConnection(models.Connection{
			SSHHost: "bastion",
			SSHPort: "2222",
			SSHUser: "deploy",
		})
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		if cfg.Port != 2222 {
			t.Errorf("Port = %d, want 2222", cfg.Port)
		}
		if cfg.Host != "bastion" || cfg.User != "deploy" {
			t.Errorf("Host/User = %q/%q", cfg.Host, cfg.User)
		}
	})
	t.Run("empty port maps to 0", func(t *testing.T) {
		cfg, err := sshConfigFromConnection(models.Connection{SSHHost: "bastion", SSHPort: ""})
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		if cfg.Port != 0 {
			t.Errorf("Port = %d, want 0 (defaults to 22 in dialSSH)", cfg.Port)
		}
	})
	t.Run("invalid port errors", func(t *testing.T) {
		_, err := sshConfigFromConnection(models.Connection{SSHHost: "b", SSHPort: "notanum"})
		if err == nil {
			t.Error("expected error for non-numeric port")
		}
	})
}

func TestDefaultDBPort(t *testing.T) {
	cases := map[string]string{
		drivers.DriverPostgres: "5432",
		drivers.DriverMySQL:    "3306",
		drivers.DriverSqlite:   "3306", // falls into default branch
	}
	for provider, want := range cases {
		if got := defaultDBPort(provider); got != want {
			t.Errorf("defaultDBPort(%q) = %q, want %q", provider, got, want)
		}
	}
}

type stubErr struct{}

func (stubErr) Error() string { return "stub connect failure" }

var errStub error = stubErr{}

func TestResolveVaultURL_EmptyReturnsURL(t *testing.T) {
	conn := models.Connection{URL: "mysql://u:p@h:3306/db"}
	got, err := resolveVaultURL(context.Background(), conn)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != conn.URL {
		t.Errorf("got %q, want %q (unchanged passthrough)", got, conn.URL)
	}
}

func TestResolveVaultURL_RunsCommand(t *testing.T) {
	want := "mysql://vault:creds@h:3306/db"
	conn := models.Connection{VaultCommand: "echo " + want}
	got, err := resolveVaultURL(context.Background(), conn)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestResolveVaultURL_NonzeroExitErrors(t *testing.T) {
	conn := models.Connection{VaultCommand: "false"}
	_, err := resolveVaultURL(context.Background(), conn)
	if err == nil {
		t.Fatal("expected error for non-zero exit")
	}
	if !strings.HasPrefix(err.Error(), "vault:") {
		t.Errorf("error %q should be prefixed with vault:", err.Error())
	}
}

func TestResolveVaultURL_EmptyOutputErrors(t *testing.T) {
	conn := models.Connection{VaultCommand: "true"}
	_, err := resolveVaultURL(context.Background(), conn)
	if err == nil || !strings.Contains(err.Error(), "no output") {
		t.Errorf("expected no-output error, got %v", err)
	}
}

func TestConnect_VaultCommandResolvesURL(t *testing.T) {
	want := "mysql://vault:creds@h:3306/db"
	stub := &stubDriver{}
	c := &Commands{DriverFor: func(string) drivers.Driver { return stub }}

	conn := models.Connection{
		Name:         "vaulted",
		Provider:     drivers.DriverMySQL,
		VaultCommand: "echo " + want,
	}
	msg := c.Connect(conn)()
	connected, ok := msg.(types.ConnectedMsg)
	if !ok {
		t.Fatalf("expected ConnectedMsg, got %T", msg)
	}
	if connected.Err != nil {
		t.Fatalf("unexpected error: %v", connected.Err)
	}
	if stub.connectedURL != want {
		t.Errorf("driver dialed %q, want vault-resolved %q", stub.connectedURL, want)
	}
}

func TestConnect_VaultCommandFailureSkipsDial(t *testing.T) {
	stub := &stubDriver{}
	c := &Commands{DriverFor: func(string) drivers.Driver { return stub }}

	conn := models.Connection{Provider: drivers.DriverMySQL, VaultCommand: "false"}
	msg := c.Connect(conn)()
	connected := msg.(types.ConnectedMsg)
	if connected.Err == nil || !strings.HasPrefix(connected.Err.Error(), "vault:") {
		t.Fatalf("expected vault error, got %v", connected.Err)
	}
	if stub.connectedURL != "" {
		t.Errorf("driver must not dial when vault resolution fails; dialed %q", stub.connectedURL)
	}
}

func TestConnect_PassesReadOnlyToDriverBeforeConnecting(t *testing.T) {
	for _, readOnly := range []bool{true, false} {
		stub := &stubDriver{}
		c := &Commands{DriverFor: func(string) drivers.Driver { return stub }}

		msg := c.Connect(models.Connection{URL: "postgres://h/db", Provider: drivers.DriverPostgres, ReadOnly: readOnly})()
		if err := msg.(types.ConnectedMsg).Err; err != nil {
			t.Fatalf("connect: %v", err)
		}
		if stub.readOnly == nil || *stub.readOnly != readOnly {
			t.Errorf("driver read-only = %v, want %v", stub.readOnly, readOnly)
		}
	}
}

func TestScopedCommandDropsResultAfterNewSession(t *testing.T) {
	stub := &stubDriver{databases: []string{"db"}}
	c := &Commands{}

	live := c.LoadDatabases(stub)
	if _, ok := live().(types.DatabasesLoadedMsg); !ok {
		t.Fatal("a command in its own session must deliver its result")
	}

	stale := c.LoadDatabases(stub)
	c.NewSession() // the user disconnected while the query was in flight
	if msg := stale(); msg != nil {
		t.Errorf("a result from the previous session must be dropped, got %T", msg)
	}
}

func TestConnect_CanceledAttemptClosesWhatItOpened(t *testing.T) {
	stub := &stubDriver{}
	c := &Commands{DriverFor: func(string) drivers.Driver { return stub }}

	cmd := c.Connect(models.Connection{URL: "postgres://h/db", Provider: drivers.DriverPostgres})
	c.NewSession() // esc while connecting
	if msg := cmd(); msg != nil {
		t.Errorf("a canceled connect must not report in, got %T", msg)
	}
	if stub.closed != 1 {
		t.Errorf("a canceled connect must close its driver, closed = %d", stub.closed)
	}
}

func TestConnect_VaultURLDecidesTheProvider(t *testing.T) {
	var asked []string
	stub := &stubDriver{}
	c := &Commands{DriverFor: func(provider string) drivers.Driver {
		asked = append(asked, provider)
		return stub
	}}

	// saved as mysql (or left blank) before the vault URL was known
	for _, saved := range []string{drivers.DriverMySQL, ""} {
		asked = nil
		conn := models.Connection{Name: "vaulted", Provider: saved, VaultCommand: "echo postgres://vault@h:5432/db"}
		if err := c.Connect(conn)().(types.ConnectedMsg).Err; err != nil {
			t.Fatalf("saved provider %q: %v", saved, err)
		}
		if len(asked) != 1 || asked[0] != drivers.DriverPostgres {
			t.Errorf("saved provider %q: driver picked for %v, want postgres from the resolved URL", saved, asked)
		}
	}

	// without a vault command the saved provider stands
	asked = nil
	conn := models.Connection{Name: "plain", Provider: drivers.DriverMySQL, URL: "mysql://h/db"}
	if err := c.Connect(conn)().(types.ConnectedMsg).Err; err != nil || len(asked) != 1 || asked[0] != drivers.DriverMySQL {
		t.Errorf("asked = %v err = %v, want the saved mysql provider", asked, err)
	}
}

func TestSplitCommand(t *testing.T) {
	cases := map[string][]string{
		`vault read -field=url secret/db`:    {"vault", "read", "-field=url", "secret/db"},
		`op read "op://Private/Prod DB/url"`: {"op", "read", "op://Private/Prod DB/url"},
		`sh -c 'echo postgres://u:p@h/db'`:   {"sh", "-c", "echo postgres://u:p@h/db"},
		`  spaced   out  `:                   {"spaced", "out"},
		`cmd --flag=""`:                      {"cmd", "--flag="},
		`cmd "" tail`:                        {"cmd", "", "tail"},
		``:                                   nil,
	}
	for line, want := range cases {
		got := splitCommand(line)
		if len(got) != len(want) {
			t.Errorf("splitCommand(%q) = %q, want %q", line, got, want)
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("splitCommand(%q)[%d] = %q, want %q", line, i, got[i], want[i])
			}
		}
	}
}

func TestConnect_CanceledAttemptDropsResolveError(t *testing.T) {
	c := &Commands{DriverFor: func(string) drivers.Driver { return nil }}
	cmd := c.Connect(models.Connection{Name: "x", URL: "bogus://x", Provider: "bogus"})
	c.NewSession()
	if msg := cmd(); msg != nil {
		t.Errorf("a canceled connect delivered %#v", msg)
	}
}

func TestTestConnection_SupersededResultIsDropped(t *testing.T) {
	c := &Commands{DriverFor: func(string) drivers.Driver { return &stubDriver{} }}
	conn := models.Connection{Name: "a", URL: "mysql://root@127.0.0.1:3306/app", Provider: drivers.DriverMySQL}
	if _, ok := c.TestConnection(conn)().(types.TestResultMsg); !ok {
		t.Fatal("a current test must deliver its result")
	}
	cmd := c.TestConnection(conn)
	c.NewSession()
	if msg := cmd(); msg != nil {
		t.Errorf("a superseded test delivered %#v", msg)
	}
}
