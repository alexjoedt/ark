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

func TestLoadEnvFileRefusesUnsettableEntryBeforeSettingAny(t *testing.T) {
	t.Setenv("ARK_ENVFILE_TEST", "")
	os.Unsetenv("ARK_ENVFILE_TEST")
	p := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(p, []byte("ARK_ENVFILE_TEST=yes\nARK_ENVFILE_NUL=a\x00b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := config.LoadEnvFile(p)
	if code, _ := exitcode.Of(err); code != exitcode.Usage {
		t.Fatalf("err %v, exit code %d, want %d", err, code, exitcode.Usage)
	}
	if _, set := os.LookupEnv("ARK_ENVFILE_TEST"); set {
		t.Fatal("variable set from a refused file")
	}
}

func TestLoadEnvFileMissingIsUsageError(t *testing.T) {
	err := config.LoadEnvFile(filepath.Join(t.TempDir(), "missing"))
	if code, _ := exitcode.Of(err); code != exitcode.Usage {
		t.Fatalf("err %v, exit code %d, want %d", err, code, exitcode.Usage)
	}
}

func TestLoadEnvFileDevNull(t *testing.T) {
	if err := config.LoadEnvFile(os.DevNull); err != nil {
		t.Fatal(err)
	}
}

func TestPreloadEnvFileSpellings(t *testing.T) {
	other := filepath.Join(t.TempDir(), "missing")
	for _, args := range [][]string{
		{"ark", "--env-file", "ENV", "snapshots"},
		{"ark", "--env-file=ENV", "snapshots"},
		{"ark", "-env-file", "ENV", "snapshots"},
		{"ark", "-env-file=ENV", "snapshots"},
		{"ark", "--env-file", other, "snapshots", "--env-file", "ENV"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Setenv("ARK_ENVFILE_TEST", "")
			os.Unsetenv("ARK_ENVFILE_TEST")
			p := writeEnv(t, 0o600)
			for i, a := range args {
				args[i] = strings.ReplaceAll(a, "ENV", p)
			}
			if err := config.PreloadEnvFile(args, takesValue); err != nil {
				t.Fatal(err)
			}
			if os.Getenv("ARK_ENVFILE_TEST") != "yes" {
				t.Fatal("env file not loaded")
			}
		})
	}
}

// takesValue stands in for the CLI's flag table.
func takesValue(name string) bool {
	switch name {
	case "env-file", "comment", "repo":
		return true
	}
	return false
}

func TestPreloadEnvFileScan(t *testing.T) {
	p := writeEnv(t, 0o600)
	missing := filepath.Join(t.TempDir(), "missing")
	tests := []struct {
		name    string
		args    []string
		loaded  bool
		wantErr int
	}{
		{"missing value", []string{"ark", "--env-file"}, false, exitcode.Usage},
		{"missing value after command", []string{"ark", "snapshots", "-env-file"}, false, exitcode.Usage},
		{"after the terminator", []string{"ark", "backup", "--", "--env-file", missing}, false, 0},
		{"after the terminator with =", []string{"ark", "backup", "--", "--env-file=" + missing}, false, 0},
		{"value of another flag", []string{"ark", "backup", "--comment", "--env-file", missing}, false, 0},
		{"value of another flag, then the flag", []string{"ark", "--comment", "x", "--env-file", p}, true, 0},
		{"plain", []string{"ark", "--env-file", p}, true, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			os.Unsetenv("ARK_ENVFILE_TEST")
			err := config.PreloadEnvFile(tt.args, takesValue)
			if code, _ := exitcode.Of(err); code != tt.wantErr {
				t.Fatalf("err %v, exit %d, want %d", err, code, tt.wantErr)
			}
			if got := os.Getenv("ARK_ENVFILE_TEST") == "yes"; got != tt.loaded {
				t.Fatalf("loaded %v, want %v", got, tt.loaded)
			}
		})
	}
}
