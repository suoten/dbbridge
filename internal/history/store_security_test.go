package history

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestNewStoreRestrictsLocalHistoryPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses ACLs rather than POSIX permission bits")
	}
	configDir := t.TempDir()
	t.Setenv("HOME", configDir)
	t.Setenv("XDG_CONFIG_HOME", configDir)

	dataDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("resolve user config directory: %v", err)
	}
	appDir := filepath.Join(dataDir, "DBBridge")

	store, err := NewStore()
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	defer store.Close()

	dirInfo, err := os.Stat(appDir)
	if err != nil {
		t.Fatalf("stat history directory: %v", err)
	}
	if dirInfo.Mode().Perm()&0077 != 0 {
		t.Errorf("history directory permissions = %o, want owner-only", dirInfo.Mode().Perm())
	}

	dbInfo, err := os.Stat(filepath.Join(appDir, "history.db"))
	if err != nil {
		t.Fatalf("stat history database: %v", err)
	}
	if dbInfo.Mode().Perm()&0077 != 0 {
		t.Errorf("history database permissions = %o, want owner-only", dbInfo.Mode().Perm())
	}
}
