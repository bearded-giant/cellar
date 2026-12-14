package backup

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bearded-giant/cellar/internal/tui/config"
)

func seedConfig(t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(root, "cellar")
	if err := os.MkdirAll(filepath.Join(dir, "saved_queries"), 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"config.toml":                       "[[database]]\nname = \"prod\"\n",
		"saved_queries/prod.toml":           "[[query]]\nname = \"users\"\nsql = \"select 1\"\n",
		filepath.Join("state", "prod.json"): `{"tabs":[{"sql":"select 1"}]}`,
	}
	for rel, body := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestBackupRoundTrip(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	dir := seedConfig(t, root)

	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	got, err := Export(out, "")
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if got != out {
		t.Fatalf("export path = %q, want %q", got, out)
	}

	// clobber the live config, then restore
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("ruined"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "saved_queries")); err != nil {
		t.Fatal(err)
	}

	aside, err := Import(out)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if aside == "" {
		t.Error("import should set the previous config aside")
	} else if b, err := os.ReadFile(filepath.Join(aside, "config.toml")); err != nil || string(b) != "ruined" {
		t.Errorf("aside dir should hold the pre-import config, got %q err %v", b, err)
	}

	for rel, want := range map[string]string{
		"config.toml":             "[[database]]\nname = \"prod\"\n",
		"saved_queries/prod.toml": "[[query]]\nname = \"users\"\nsql = \"select 1\"\n",
		"state/prod.json":         `{"tabs":[{"sql":"select 1"}]}`,
	} {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("restored %s: %v", rel, err)
		}
		if string(b) != want {
			t.Errorf("restored %s = %q, want %q", rel, b, want)
		}
	}
}

func TestImportRejectsTraversal(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	hostile := filepath.Join(t.TempDir(), "evil.tar.gz")
	f, err := os.Create(hostile)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	body := []byte("pwned")
	if err := tw.WriteHeader(&tar.Header{Name: "../evil.txt", Mode: 0o600, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	for _, c := range []io.Closer{tw, gz, f} {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := Import(hostile); err == nil || !strings.Contains(err.Error(), "suspicious") {
		t.Errorf("hostile path must be rejected, got err=%v", err)
	}
}

func TestConfigSetGetAndBackupDirExport(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	seedConfig(t, root)
	cfgPath := filepath.Join(root, "cellar", "config.toml")

	bd := filepath.Join(root, "backups")
	if _, err := config.SetAppSetting(cfgPath, "backupdir", bd); err != nil {
		t.Fatalf("set: %v", err)
	}
	name, v, err := config.GetAppSetting(cfgPath, "BackupDir")
	if err != nil || name != "BackupDir" || v != bd {
		t.Fatalf("get = %q %q %v, want BackupDir %q", name, v, err, bd)
	}
	// connections survive the settings round-trip
	if b, _ := os.ReadFile(cfgPath); !strings.Contains(string(b), "prod") {
		t.Fatalf("config lost connections on settings write:\n%s", b)
	}

	out, err := Export("", ExpandHome(v))
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if filepath.Dir(out) != bd {
		t.Errorf("default export landed in %s, want BackupDir %s", filepath.Dir(out), bd)
	}
}

func TestExportNothingToBackUp(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, err := Export("", ""); err == nil {
		t.Error("export with no config dir must error")
	}
}

func writeArchive(t *testing.T, entries map[string]int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "in.tar.gz")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, mode := range entries {
		body := []byte("x")
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []io.Closer{tw, gz, f} {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestImportFailureLeavesLiveConfig(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	dir := seedConfig(t, root)

	aside, err := Import(writeArchive(t, map[string]int64{"config.toml": 0o600, "../evil.txt": 0o600}))
	if err == nil {
		t.Fatal("hostile archive must fail")
	}
	if aside != "" {
		t.Errorf("failed import must not move the live config, aside = %q", aside)
	}
	b, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	if err != nil || !strings.Contains(string(b), "prod") {
		t.Errorf("live config must survive a failed import, got %q err %v", b, err)
	}
	left, _ := filepath.Glob(filepath.Join(root, "cellar.*"))
	if len(left) != 0 {
		t.Errorf("failed import left scratch dirs: %v", left)
	}
}

func TestImportAcceptsDottedNamesAndForcesMode(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	dir := seedConfig(t, root)

	if _, err := Import(writeArchive(t, map[string]int64{"state/prod..db.json": 0o644})); err != nil {
		t.Fatalf("a name containing '..' that stays inside the dir must import: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, "state", "prod..db.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("restored file mode = %o, want 600", info.Mode().Perm())
	}
}
