package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexjoedt/ark/cmd/ark/internal/config"
	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
)

func writeEnv(t *testing.T, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(p, []byte("ARK_ENVFILE_TEST=yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadEnvFilePermissions(t *testing.T) {
	for _, tc := range []struct {
		mode    os.FileMode
		refused bool
	}{
		{0o600, false},
		{0o644, false},
		{0o620, true},
		{0o602, true},
		{0o666, true},
	} {
		t.Run(tc.mode.String(), func(t *testing.T) {
			t.Setenv("ARK_ENVFILE_TEST", "")
			os.Unsetenv("ARK_ENVFILE_TEST")
			t.Cleanup(func() { os.Unsetenv("ARK_ENVFILE_TEST") })
			err := config.LoadEnvFile(writeEnv(t, tc.mode))
			_, set := os.LookupEnv("ARK_ENVFILE_TEST")
			if tc.refused {
				if err == nil || !strings.Contains(err.Error(), "env-file") {
					t.Fatalf("mode %v loaded, err %v", tc.mode, err)
				}
				if code, _ := exitcode.Of(err); code != exitcode.Usage {
					t.Fatalf("exit code %d, want %d", code, exitcode.Usage)
				}
				if set {
					t.Fatal("variable set from a refused file")
				}
				return
			}
			if err != nil || !set {
				t.Fatalf("mode %v refused: %v (set %v)", tc.mode, err, set)
			}
		})
	}
}

func TestLoadEnvFileKeepsExistingVariable(t *testing.T) {
	t.Setenv("ARK_ENVFILE_TEST", "real")
	if err := config.LoadEnvFile(writeEnv(t, 0o600)); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("ARK_ENVFILE_TEST"); got != "real" {
		t.Fatalf("got %q", got)
	}
}

func TestLoadEnvFileRefusesAForeignOwner(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to chown")
	}
	p := writeEnv(t, 0o600)
	if err := os.Chown(p, 12345, -1); err != nil {
		t.Fatal(err)
	}
	if err := config.LoadEnvFile(p); err == nil {
		t.Fatal("foreign-owned file loaded")
	}
}
