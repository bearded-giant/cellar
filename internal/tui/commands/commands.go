package commands

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/bearded-giant/cellar/drivers"
	"github.com/bearded-giant/cellar/internal/backup"
	"github.com/bearded-giant/cellar/internal/tui/config"
	"github.com/bearded-giant/cellar/internal/tui/types"
	"github.com/bearded-giant/cellar/models"
)

// Commands holds the dependencies for the tea.Cmd factories. The config loader
// and saver back the persistence layer; DriverFor is the injectable provider
// picker so connect-flow tests can substitute a stub driver.
type Commands struct {
	// settings and :import write the config while commands on other goroutines read it
	cfgMu     sync.Mutex
	cfg       *config.Config
	DriverFor func(provider string) drivers.Driver

	session atomic.Int64
}

// commands still in flight for the previous session drop their result instead of delivering it into the next one
func (c *Commands) NewSession() {
	if c != nil {
		c.session.Add(1)
	}
}

func (c *Commands) scoped(run func() tea.Msg) tea.Cmd {
	gen := c.session.Load()
	return func() tea.Msg {
		msg := run()
		if c.session.Load() != gen {
			return nil
		}
		return msg
	}
}

// AppConfig exposes the live in-memory app settings (nil when no config was
// loaded) so the settings screen edits the same values queries read.
func (c *Commands) AppConfig() *models.AppConfig {
	c.cfgMu.Lock()
	defer c.cfgMu.Unlock()
	if c.cfg == nil {
		return nil
	}
	return c.cfg.AppConfig
}

// ApplySetting changes one app setting in memory; the caller persists it.
func (c *Commands) ApplySetting(key, value string) (string, error) {
	c.cfgMu.Lock()
	defer c.cfgMu.Unlock()
	if c.cfg == nil || c.cfg.AppConfig == nil {
		return "", errors.New("no config loaded")
	}
	return config.ApplyAppSetting(c.cfg.AppConfig, key, value)
}

// ConfigPath is the global config file backing this session ("" in tests).
func (c *Commands) ConfigPath() string {
	c.cfgMu.Lock()
	defer c.cfgMu.Unlock()
	if c.cfg == nil {
		return ""
	}
	return c.cfg.ConfigFile
}

// ExportBackup archives the config dir (same as `cellar export`), honoring the
// live BackupDir setting; out overrides the destination when non-empty.
func (c *Commands) ExportBackup(out string) tea.Cmd {
	return func() tea.Msg {
		c.cfgMu.Lock()
		dir := ""
		if c.cfg != nil && c.cfg.AppConfig != nil {
			dir = backup.ExpandHome(c.cfg.AppConfig.BackupDir)
		}
		c.cfgMu.Unlock()
		path, err := backup.Export(backup.ExpandHome(out), dir)
		return types.BackupDoneMsg{Path: path, Err: err}
	}
}

// ImportBackup restores an export archive (previous config dir is set aside).
func (c *Commands) ImportBackup(path string) tea.Cmd {
	return func() tea.Msg {
		aside, err := backup.Import(backup.ExpandHome(path))
		return types.BackupRestoredMsg{Aside: aside, Err: err}
	}
}

// ReloadConfig re-reads the config file into the live config (after a restore)
// and emits the fresh connection list.
func (c *Commands) ReloadConfig() tea.Cmd {
	return func() tea.Msg {
		path := c.ConfigPath()
		if path == "" {
			return types.ConnectionsLoadedMsg{}
		}
		fresh, err := config.LoadConfig(path)
		if err != nil {
			return types.ConnectionsLoadedMsg{Err: err}
		}
		c.cfgMu.Lock()
		defer c.cfgMu.Unlock()
		*c.cfg = *fresh
		return types.ConnectionsLoadedMsg{Connections: c.cfg.Connections}
	}
}

func defaultDriverFor(provider string) drivers.Driver {
	switch provider {
	case drivers.DriverMySQL:
		return &drivers.MySQL{}
	case drivers.DriverPostgres:
		return &drivers.Postgres{}
	case drivers.DriverSqlite:
		return &drivers.SQLite{}
	default:
		return nil
	}
}

func New(cfg *config.Config) *Commands {
	return &Commands{
		cfg:       cfg,
		DriverFor: defaultDriverFor,
	}
}

func (c *Commands) Config() *config.Config { return c.cfg }

const defaultQueryRowLimit = 5000

// queryRowLimit resolves the editor fetch cap: 0/unset = default, -1 = unlimited.
func (c *Commands) queryRowLimit() int {
	c.cfgMu.Lock()
	defer c.cfgMu.Unlock()
	if c.cfg == nil || c.cfg.AppConfig == nil || c.cfg.AppConfig.QueryRowLimit == 0 {
		return defaultQueryRowLimit
	}
	if c.cfg.AppConfig.QueryRowLimit < 0 {
		return 0
	}
	return c.cfg.AppConfig.QueryRowLimit
}

func (c *Commands) statementTimeout() time.Duration {
	c.cfgMu.Lock()
	defer c.cfgMu.Unlock()
	if c.cfg == nil || c.cfg.AppConfig == nil || c.cfg.AppConfig.StatementTimeout <= 0 {
		return 0
	}
	return time.Duration(c.cfg.AppConfig.StatementTimeout) * time.Second
}

// capQueryRows trims the limit+1 truncation probe row (see Driver.ExecuteQuery).
func capQueryRows(rows [][]string, total, limit int) ([][]string, int, bool) {
	if limit <= 0 || total <= limit {
		return rows, total, false
	}
	return rows[:limit+1], limit, true // header + limit data rows
}

func (c *Commands) saveConnections(conns []models.Connection) error {
	c.cfgMu.Lock()
	defer c.cfgMu.Unlock()
	if c.cfg == nil {
		return nil
	}
	return c.cfg.SaveConnections(conns)
}
