package config_test

import (
	"maps"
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

func loadEnvText(t *testing.T, text string) (map[string]string, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"ENVT_A", "ENVT_B", "ENVT_C"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	err := config.LoadEnvFile(p)
	got := map[string]string{}
	for _, k := range []string{"ENVT_A", "ENVT_B", "ENVT_C"} {
		if v, ok := os.LookupEnv(k); ok {
			got[k] = v
		}
	}
	return got, err
}

func TestEnvFileSyntax(t *testing.T) {
	t.Setenv("HOME", "/home/x")
	for _, tc := range []struct {
		name, text string
		want       map[string]string
	}{
		{"plain", "ENVT_A=v\n", map[string]string{"ENVT_A": "v"}},
		{"no final newline", "ENVT_A=v", map[string]string{"ENVT_A": "v"}},
		{"comment and blank", "# c\n\n  # indented\nENVT_A=v\n", map[string]string{"ENVT_A": "v"}},
		{"export", "export ENVT_A=v\nexport\tENVT_B=w\n", map[string]string{"ENVT_A": "v", "ENVT_B": "w"}},
		{"trimmed", "ENVT_A=  v w \t\n", map[string]string{"ENVT_A": "v w"}},
		{"empty value", "ENVT_A=\n", map[string]string{"ENVT_A": ""}},
		{"double quotes", "ENVT_A=\"  a b \"\n", map[string]string{"ENVT_A": "  a b "}},
		{"single quotes", "ENVT_A='a $HOME'\n", map[string]string{"ENVT_A": "a $HOME"}},
		{"no escapes", `ENVT_A="a\nb\"` + "\n", map[string]string{"ENVT_A": `a\nb\`}},
		{"dollar", "ENVT_A=p$HOME\nENVT_B=${HOME}$\n", map[string]string{"ENVT_A": "p$HOME", "ENVT_B": "${HOME}$"}},
		{"equals in value", "ENVT_A=a=b==\n", map[string]string{"ENVT_A": "a=b=="}},
		{"hash in value", "ENVT_A=a # b\nENVT_B=a#b\n", map[string]string{"ENVT_A": "a # b", "ENVT_B": "a#b"}},
		{"quote inside", "ENVT_A=it's\nENVT_B=a\"b\n", map[string]string{"ENVT_A": "it's", "ENVT_B": `a"b`}},
		{"crlf", "ENVT_A=v\r\nENVT_B=\"w\"\r\n", map[string]string{"ENVT_A": "v", "ENVT_B": "w"}},
		{"other whitespace stays", "ENVT_A=v\u00a0\nENVT_B=\vw\f\n", map[string]string{"ENVT_A": "v\u00a0", "ENVT_B": "\vw\f"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := loadEnvText(t, tc.text)
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEnvFileRefusesALineWithItsNumberAndNeverItsValue(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"no equals", "ENVT_A=v\nsecretvalue\n", "line 2"},
		{"bad name", "\n1ENVT=secretvalue\n", "line 2"},
		{"space in name", "ENVT A=secretvalue\n", "line 1"},
		{"empty name", "=secretvalue\n", "line 1"},
		{"colon instead of equals", "ENVT_A: secretvalue==\n", "line 1"},
		{"wrapped base64", "ENVT_A=aGVsbG8\nsecretvalue+d29y==\n", "line 2"},
		{"unclosed quote", "# c\nENVT_A=\"secretvalue\n", "line 2"},
		{"mixed quotes", "ENVT_A='secretvalue\"\n", "line 1"},
		{"lone quote", "ENVT_A='\n", "line 1"},
		{"repeated key", "ENVT_A=1\nENVT_B=2\nENVT_A=secretvalue\n", "line 3"},
		{"nul", "ENVT_A=a\x00secretvalue\n", "line 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := loadEnvText(t, tc.text)
			if code, _ := exitcode.Of(err); code != exitcode.Usage {
				t.Fatalf("err %v, exit code %d, want %d", err, code, exitcode.Usage)
			}
			if !strings.Contains(err.Error(), "env-file") || !strings.Contains(err.Error(), tc.want) ||
				!strings.Contains(err.Error(), "/env") {
				t.Errorf("error %q does not name the file and %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "secretvalue") {
				t.Errorf("error %q holds the value", err)
			}
			if len(got) != 0 {
				t.Errorf("set %q from a refused file", got)
			}
		})
	}
}

func TestEnvFileKeepsAVariableAlreadySet(t *testing.T) {
	t.Setenv("ENVT_A", "real")
	p := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(p, []byte("ENVT_A=file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.LoadEnvFile(p); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("ENVT_A"); got != "real" {
		t.Errorf("got %q, want the variable of the environment", got)
	}
}
