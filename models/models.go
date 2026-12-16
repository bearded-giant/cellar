package models

import "time"

type AppConfig struct {
	DefaultPageSize              int
	DisableSidebar               bool
	MaxQueryHistoryPerConnection int
	// QueryRowLimit caps editor SELECT fetches; 0 = default (5000), -1 = unlimited.
	QueryRowLimit int
	// BackupDir is where `cellar export` writes archives when no path is given
	// ("" = current directory). Supports a leading ~/.
	BackupDir string
	// StatementTimeout is the SQL editor session's statement_timeout in seconds
	// (postgres; 0 = none). Browse and metadata connections are not bounded.
	StatementTimeout int
}

type Connection struct {
	Name string

	// either use this directly
	URL string

	// or parse manually
	Provider  string
	Username  string
	Password  string
	Hostname  string
	Port      string
	DBName    string
	URLParams string

	ReadOnly bool

	// Native SSH tunnel. When UseSSH is set, the DB connection is forwarded
	// through SSHHost before dialing. Passphrase/password are never persisted.
	UseSSH          bool   `toml:"use_ssh,omitempty"`
	SSHHost         string `toml:"ssh_host,omitempty"`
	SSHPort         string `toml:"ssh_port,omitempty"`
	SSHUser         string `toml:"ssh_user,omitempty"`
	SSHKeyFile      string `toml:"ssh_key_file,omitempty"`
	SSHProxyCommand string `toml:"ssh_proxy_command,omitempty"`
	SSHPassphrase   string `toml:"ssh_passphrase,omitempty"`
	SSHPassword     string `toml:"ssh_password,omitempty"`

	// Schemas filters the schemas shown in the tree (PostgreSQL only).
	// If empty, all schemas are shown.
	Schemas []string

	// DefaultSchema (PostgreSQL) is auto-expanded + focused on connect so you
	// land in its tables. Empty = no default. Does not hide other schemas.
	DefaultSchema string `toml:"default_schema,omitempty"`

	// VaultCommand resolves credentials at connect time: its stdout replaces URL
	// for the dial. Only the command persists — resolved creds stay in memory.
	VaultCommand string `toml:"vault_command,omitempty"`

	Commands []*Command
}

type KeymapConfig map[string]map[string]string

type Command struct {
	Command      string
	WaitForPort  string
	SaveOutputTo string
	Timeout      int // Timeout in seconds for command to start (default: 5)
}

type StateChange struct {
	Value interface{}
	Key   string
}

type (
	CellValueType int8
	DMLType       int8
)

// This is not a direct map of the database types, but rather a way to represent them in the UI.
// So the String type is a representation of the cell value in the UI table and the others are
// just a representation of the values that you can put in the database but not in the UI as a string of characters.
const (
	Empty CellValueType = iota
	Null
	Default
	String
)

type CellValue struct {
	Value            any
	Column           string
	TableColumnIndex int
	TableRowIndex    int
	Type             CellValueType
}

const (
	DMLUpdateType DMLType = iota
	DMLDeleteType
	DMLInsertType
)

type PrimaryKeyInfo struct {
	Name  string
	Value any
}

func (pki PrimaryKeyInfo) Equal(other PrimaryKeyInfo) bool {
	return pki.Name == other.Name && pki.Value == other.Value
}

type DBDMLChange struct {
	Database       string
	Table          string
	PrimaryKeyInfo []PrimaryKeyInfo
	Values         []CellValue
	Type           DMLType
}

type DatabaseTableColumn struct {
	Field   string
	Type    string
	Null    string
	Key     string
	Default string
	Extra   string
}

type Query struct {
	Query string
	Args  []interface{}
}

type SidebarEditingCommitParams struct {
	ColumnName string
	NewValue   string
	Type       CellValueType
}

// QueryHistoryItem represents a single entry in the query history.
type QueryHistoryItem struct {
	QueryText string
	Timestamp time.Time
}
