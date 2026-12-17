package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// releaseRepo is a repository on main with the layout scripts/release.sh reads:
// arkrest with a go.mod and one file, and cmd/ark/go.mod.
type releaseRepo struct {
	t   *testing.T
	dir string
}

// repoEnv is the environment without the variables that point git at another
// repository: git sets them for hooks and for the commands of a rebase.
func repoEnv() []string {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") })
	return append(env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
}

func (r releaseRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.CommandContext(r.t.Context(), "git", args...)
	cmd.Dir = r.dir
	cmd.Env = repoEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r releaseRepo) write(name, content string) {
	r.t.Helper()
	p := filepath.Join(r.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// commit writes the files and commits them.
func (r releaseRepo) commit(files map[string]string) {
	r.t.Helper()
	for name, content := range files {
		r.write(name, content)
	}
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "c")
}

func newReleaseRepo(t *testing.T, pin string) releaseRepo {
	t.Helper()
	script, err := os.ReadFile("../../scripts/release.sh")
	if err != nil {
		t.Fatal(err)
	}
	r := releaseRepo{t: t, dir: t.TempDir()}
	r.git("init", "-q", "-b", "main")
	r.write("scripts/release.sh", string(script))
	r.commit(map[string]string{
		"arkrest/rest.go":    "package arkrest\n",
		"arkrest/go.mod":     "module github.com/alexjoedt/ark/arkrest\n",
		"cmd/ark/go.mod":     "module github.com/alexjoedt/ark/cmd/ark\n\nrequire github.com/alexjoedt/ark/arkrest " + pin + "\n",
		"scripts/release.sh": string(script),
	})
	return r
}

// release runs the script as a dry run of a pushing release and returns its
// output and whether it failed.
func (r releaseRepo) release(version string) (string, bool) {
	r.t.Helper()
	cmd := exec.CommandContext(r.t.Context(), "bash", "scripts/release.sh", "--dry-run", "--push", version)
	cmd.Dir = r.dir
	cmd.Env = repoEnv()
	out, err := cmd.CombinedOutput()
	return string(out), err != nil
}

func TestReleaseVersionsArkrestOnItsOwn(t *testing.T) {
	r := newReleaseRepo(t, "v0.1.0")
	for _, tt := range []struct {
		name, version, want string
		tagged              bool
	}{
		{"first", "1.3.0", "arkrest/v0.1.0", true},
		{"first of a rc", "1.3.0-rc.2", "arkrest/v0.1.0-rc.2", true},
	} {
		out, failed := r.release(tt.version)
		if failed || !strings.Contains(out, "git tag -a "+tt.want+" ") {
			t.Errorf("%s: failed %v, want a tag %s in\n%s", tt.name, failed, tt.want, out)
		}
	}

	// arkrest/v0.1.0 exists, only its go.mod moved since
	r.git("tag", "arkrest/v0.1.0")
	r.commit(map[string]string{"arkrest/go.mod": "module github.com/alexjoedt/ark/arkrest\n\ngo 1.27.5\n"})
	out, failed := r.release("1.3.0")
	if failed || strings.Contains(out, "git tag -a arkrest/") || !strings.Contains(out, "and arkrest v0.1.0'") {
		t.Errorf("unchanged arkrest: failed %v, want no arkrest tag and cmd/ark on v0.1.0 in\n%s", failed, out)
	}

	r.commit(map[string]string{"arkrest/rest.go": "package arkrest\n\nconst X = 1\n"})
	for version, want := range map[string]string{"1.3.0": "arkrest/v0.2.0", "1.3.0-rc.3": "arkrest/v0.2.0-rc.3"} {
		out, failed := r.release(version)
		if failed || !strings.Contains(out, "git tag -a "+want+" ") || !strings.Contains(out, "and arkrest "+
			strings.TrimPrefix(want, "arkrest/")+"'") {
			t.Errorf("changed arkrest, %s: failed %v, want %s in\n%s", version, failed, want, out)
		}
	}

	// the final release after it ran: the tag exists, the tree is the same, and
	// the push may have been what failed
	r.git("tag", "arkrest/v0.2.0")
	if out, failed := r.release("1.3.0"); failed || strings.Contains(out, "git tag -a arkrest/") ||
		!strings.Contains(out, "git push origin arkrest/v0.2.0\n") {
		t.Errorf("resumed release: failed %v, want arkrest/v0.2.0 pushed and no new arkrest tag in\n%s", failed, out)
	}
}

// An arkrest rc tag left by an abandoned root version is not taken for code
// that changed since.
func TestReleaseCandidateTagsTheArkrestOfItsTree(t *testing.T) {
	r := newReleaseRepo(t, "v0.1.0")
	r.git("tag", "arkrest/v0.1.0-rc.1")
	if out, failed := r.release("1.3.0-rc.1"); failed || strings.Contains(out, "git tag -a arkrest/") ||
		!strings.Contains(out, "and arkrest v0.1.0-rc.1'") {
		t.Errorf("same code: failed %v, want cmd/ark on the v0.1.0-rc.1 that exists in\n%s", failed, out)
	}

	r.commit(map[string]string{"arkrest/rest.go": "package arkrest\n\nconst X = 1\n"})
	if out, failed := r.release("1.4.0-rc.1"); failed || !strings.Contains(out, "git tag -a arkrest/v0.1.0-rc.2 ") ||
		!strings.Contains(out, "and arkrest v0.1.0-rc.2'") {
		t.Errorf("changed code: failed %v, want a tag arkrest/v0.1.0-rc.2 in\n%s", failed, out)
	}
}

func TestReleaseRepoIgnoresAnInheritedGitDir(t *testing.T) {
	other := filepath.Join(t.TempDir(), "other")
	t.Setenv("GIT_DIR", other)
	r := newReleaseRepo(t, "v0.1.0")
	if out, failed := r.release("1.3.0"); failed {
		t.Errorf("release: %s", out)
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Errorf("the repository in GIT_DIR was touched: %v", err)
	}
}

func TestReleaseRefusesAStaleArkrestPin(t *testing.T) {
	r := newReleaseRepo(t, "v0.0.0-20261217113833-0123456789ab")
	if out, failed := r.release("1.3.0"); !failed || !strings.Contains(out, "not on main") {
		t.Errorf("a pin to a commit that is not on main: failed %v\n%s", failed, out)
	}

	head := r.git("rev-parse", "--short=12", "HEAD")
	r.write("cmd/ark/go.mod", "module github.com/alexjoedt/ark/cmd/ark\n\n"+
		"require github.com/alexjoedt/ark/arkrest v0.0.0-20261217113833-"+head+"\n")
	r.git("commit", "-q", "-am", "pin")
	if out, failed := r.release("1.3.0"); failed {
		t.Errorf("a pin to the tip: %s", out)
	}

	r.commit(map[string]string{"arkrest/rest.go": "package arkrest\n\nconst X = 1\n"})
	if out, failed := r.release("1.3.0"); !failed || !strings.Contains(out, "behind arkrest/") {
		t.Errorf("a pin behind arkrest/: failed %v\n%s", failed, out)
	}

	// the root tag is public, a re-pin would move main away from it
	r.git("tag", "v1.3.0")
	if out, failed := r.release("1.3.0"); failed || !strings.Contains(out, "warning: cmd/ark requires arkrest") {
		t.Errorf("a stale pin after the root tag: failed %v, want a warning\n%s", failed, out)
	}
}
