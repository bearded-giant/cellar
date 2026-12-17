package commands

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/bearded-giant/cellar/internal/tui/config"
	"github.com/bearded-giant/cellar/internal/tui/types"
)

// only the race detector can fail this: go test -race ./internal/tui/commands
func TestConfig_ReloadAndSettingsDoNotRaceRunningCommands(t *testing.T) {
	cfg, err := config.LoadConfig(filepath.Join(t.TempDir(), "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	c := New(cfg)

	var wg sync.WaitGroup
	run := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				f()
			}
		}()
	}
	run(func() { _ = c.ReloadConfig()() })
	run(func() { _ = c.RunQuery(&stubDriver{queryRows: [][]string{{"x"}}}, "SELECT 1", false, "")() })
	run(func() { _ = c.statementTimeout() })
	run(func() { _ = c.LoadConnections()().(types.ConnectionsLoadedMsg) })
	run(func() { _ = c.ReorderConnections(nil)() })
	// the settings screen, on the UI goroutine
	run(func() {
		if _, err := c.ApplySetting("QueryRowLimit", "250"); err != nil {
			t.Error(err)
		}
		if ac := c.AppConfig(); ac == nil {
			t.Error("no app config")
		}
	})
	wg.Wait()
}
