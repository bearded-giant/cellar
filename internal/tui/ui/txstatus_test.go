package ui

import (
	"strings"
	"testing"

	"github.com/bearded-giant/cellar/drivers"
	"github.com/bearded-giant/cellar/internal/tui/types"
	"github.com/bearded-giant/cellar/models"
)

type txDriver struct {
	drivers.Driver
	status string
}

func (d txDriver) TxStatus() string { return d.status }

func TestStatusBarShowsTransactionState(t *testing.T) {
	m := Model{}
	if strings.Contains(m.getStatusBar(), "TXN") {
		t.Error("no driver: no transaction badge")
	}

	m.ActiveDriver = txDriver{status: ""}
	if strings.Contains(m.getStatusBar(), "TXN") {
		t.Error("idle session: no transaction badge")
	}

	m.ActiveDriver = txDriver{status: "open"}
	if got := m.getStatusBar(); !strings.Contains(got, "TXN") || strings.Contains(got, "FAILED") {
		t.Errorf("open transaction badge missing: %q", got)
	}

	m.ActiveDriver = txDriver{status: "failed"}
	if got := m.getStatusBar(); !strings.Contains(got, "TXN FAILED") {
		t.Errorf("failed transaction badge missing: %q", got)
	}
}

func TestDisconnectConfirmWarnsAboutOpenTransaction(t *testing.T) {
	m := Model{ConfirmType: "disconnect", Screen: types.ScreenConfirmDelete, CurrentConn: &models.Connection{Name: "prod"}}
	m.ActiveDriver = txDriver{status: "open"}
	if got := m.viewConfirmDelete(); !strings.Contains(got, "rolled back") {
		t.Errorf("confirm text must warn about the open transaction: %q", got)
	}
	m.ActiveDriver = txDriver{}
	if got := m.viewConfirmDelete(); strings.Contains(got, "rolled back") {
		t.Errorf("no warning without a transaction: %q", got)
	}
}
