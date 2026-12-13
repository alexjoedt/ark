package arkdocker

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	dockerclient "github.com/moby/moby/client"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkfs"
	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/arkmem"
)

func testRepo(t *testing.T, b ark.Backend) *ark.Repository {
	t.Helper()
	ctx := context.Background()
	if err := ark.Init(ctx, b, ark.NoPassword()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	repo, err := ark.Open(ctx, b, ark.NoPassword())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	return repo
}

func testEngine(t *testing.T) *Engine {
	t.Helper()
	return testEngineOn(t, arkmem.New())
}

// testEngineOn returns an engine over a fresh repository in b.
func testEngineOn(t *testing.T, b ark.Backend, opts ...Option) *Engine {
	t.Helper()
	// The sleep container ignores SIGTERM, a short timeout keeps the kill quick.
	e, err := New(testRepo(t, b), append([]Option{WithStopTimeout(time.Second)}, opts...)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

// onEachBackend runs fn with an engine over arkmem and over arklocal: a
// volume is the one source a backup reads as a stream, and the backends differ
// in how they store what it writes. The sftp runs are in cmd/ark, whose module
// may depend on pkg/sftp.
func onEachBackend(t *testing.T, fn func(t *testing.T, e *Engine)) {
	t.Helper()
	t.Run("arkmem", func(t *testing.T) { fn(t, testEngine(t)) })
	t.Run("arklocal", func(t *testing.T) {
		b, err := arklocal.New(t.TempDir())
		if err != nil {
			t.Fatalf("arklocal.New: %v", err)
		}
		fn(t, testEngineOn(t, b))
	})
}

// fixture is what the round trip carries: files, a directory, a hardlink and
// a symlink, with a private mode on one file.
const fixture = "mkdir -p /data/d && echo hello > /data/d/a.txt && printf 'bin\\0\\377' > /data/b.bin && " +
	"chmod 600 /data/b.bin && ln /data/d/a.txt /data/hard.txt && ln -s d/a.txt /data/soft && " +
	"echo x > /data/suid && chmod 4755 /data/suid && mkdir /data/sgid /data/sticky && " +
	"chmod 2775 /data/sgid && chmod 1777 /data/sticky"

// listing prints every entry with type, mode and link count, the file
// hashes and the symlink targets, so two volumes compare as strings.
const listing = "cd /data && find . -mindepth 1 | sort | while read -r p; do echo \"$p $(stat -c '%F %a %h' \"$p\")\"; done; " +
	"find . -type f | sort | xargs md5sum; for l in $(find . -type l | sort); do echo \"$l -> $(readlink \"$l\")\"; done"

func volumeListing(t *testing.T, c *Client, volume string) string {
	t.Helper()
	return runListing(t, c, volume, listing)
}

// rawVolumeListing is volumeListing with names that are not valid UTF-8:
// container logs replace such bytes, so the listing travels as hex.
func rawVolumeListing(t *testing.T, c *Client, volume string) string {
	t.Helper()
	raw := runListing(t, c, volume, "{ "+listing+"; } | od -An -tx1 -v | tr -d ' \\n'")
	out, err := hex.DecodeString(raw)
	if err != nil {
		t.Fatalf("decode listing: %v, output %q", err, raw)
	}
	return string(out)
}

func runListing(t *testing.T, c *Client, volume, script string) string {
	t.Helper()
	ctx := context.Background()
	out, err := c.runContainer(
		ctx,
		c.helperConfig("sh", "-c", script),
		&container.HostConfig{
			Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: volume, Target: "/data", ReadOnly: true}},
		},
	)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	return out
}

// sleeper starts a plain container that keeps the volume in use and returns
// its ID. It is not a helper, so the engine counts it.
func sleeper(t *testing.T, c *Client, volume string) string {
	t.Helper()
	ctx := context.Background()
	resp, err := c.cli.ContainerCreate(ctx, dockerclient.ContainerCreateOptions{
		Config: &container.Config{Image: c.helperImage, Cmd: []string{"sleep", "300"}},
		HostConfig: &container.HostConfig{
			Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: volume, Target: "/data"}},
		},
	})
	if err != nil {
		t.Fatalf("create sleeper: %v", err)
	}
	t.Cleanup(func() { c.removeContainer(resp.ID) })
	if _, err := c.cli.ContainerStart(ctx, resp.ID, dockerclient.ContainerStartOptions{}); err != nil {
		t.Fatalf("start sleeper: %v", err)
	}
	return resp.ID
}

func containerState(t *testing.T, c *Client, id string) string {
	t.Helper()
	info, err := c.Container(context.Background(), id)
	if err != nil {
		t.Fatalf("inspect %s: %v", id[:12], err)
	}
	return info.State
}

// watchStopped polls the container until stop is called and reports
// whether it was ever seen not running.
func watchStopped(c *Client, id string) (sawStopped *atomic.Bool, stop func()) {
	sawStopped = new(atomic.Bool)
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			select {
			case <-done:
				return
			case <-time.After(50 * time.Millisecond):
				info, err := c.Container(context.Background(), id)
				if err == nil && info.State != string(container.StateRunning) {
					sawStopped.Store(true)
				}
			}
		}
	}()
	return sawStopped, func() { close(done); <-finished }
}

func TestVolumeRoundTrip(t *testing.T) {
	c := testClient(t)
	onEachBackend(t, func(t *testing.T, e *Engine) { volumeRoundTrip(t, c, e) })
}

func volumeRoundTrip(t *testing.T, c *Client, e *Engine) {
	ctx := context.Background()
	vol := testVolume(t, c)

	if err := runInVolume(ctx, c, vol, []string{"sh", "-c", fixture}); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	want := volumeListing(t, c, vol)
	if !strings.Contains(want, "./hard.txt regular file 644 2") {
		t.Fatalf("fixture has no hardlink pair:\n%s", want)
	}
	for _, line := range []string{"./suid regular file 4755 1", "./sgid directory 2775 2", "./sticky directory 1777 2"} {
		if !strings.Contains(want, line) {
			t.Fatalf("fixture lacks %q:\n%s", line, want)
		}
	}

	user := sleeper(t, c, vol)
	sawStopped, stopWatching := watchStopped(c, user)
	snap, err := e.BackupVolume(ctx, vol)
	stopWatching()
	if err != nil {
		t.Fatalf("BackupVolume: %v", err)
	}
	if !sawStopped.Load() {
		t.Error("the container using the volume was never stopped during the backup")
	}
	if got := containerState(t, c, user); got != string(container.StateRunning) {
		t.Errorf("the container is %q after the backup, want running", got)
	}
	if snap.SourceName != vol || snap.SourceType != SourceTypeDockerVolume {
		t.Errorf("snapshot source is %s/%s, want %s/%s", snap.SourceType, snap.SourceName, SourceTypeDockerVolume, vol)
	}

	ctr, err := c.Container(ctx, user)
	if err != nil {
		t.Fatalf("inspect the container: %v", err)
	}
	for key, want := range map[string]string{
		"ark/container.0.name":     ctr.Name,
		"ark/container.0.image":    imageReference(c.helperImage),
		"ark/container.0.image_id": ctr.ImageID,
		"ark/container.0.state":    "running",
	} {
		if got := snap.Labels[key]; got == "" || got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}

	// Drop the volume, a restore has to create it again.
	c.removeContainer(user)
	if _, err := c.cli.VolumeRemove(ctx, vol, dockerclient.VolumeRemoveOptions{Force: true}); err != nil {
		t.Fatalf("remove volume: %v", err)
	}
	if _, err := e.RestoreVolume(ctx, snap.ID, vol); err != nil {
		t.Fatalf("RestoreVolume into the removed volume: %v", err)
	}
	if got := volumeListing(t, c, vol); got != want {
		t.Errorf("restored volume differs\n--- want\n%s--- got\n%s", want, got)
	}

	// Restore over a volume in use: contents replaced, container back.
	if err := runInVolume(
		ctx,
		c,
		vol,
		[]string{"sh", "-c", "echo stale > /data/stale.txt && rm /data/soft"},
	); err != nil {
		t.Fatalf("dirty the volume: %v", err)
	}
	user = sleeper(t, c, vol)
	sawStopped, stopWatching = watchStopped(c, user)
	_, err = e.RestoreVolume(ctx, snap.ID, vol)
	stopWatching()
	if err != nil {
		t.Fatalf("RestoreVolume over the used volume: %v", err)
	}
	if !sawStopped.Load() {
		t.Error("the container using the volume was never stopped during the restore")
	}
	if got := containerState(t, c, user); got != string(container.StateRunning) {
		t.Errorf("the container is %q after the restore, want running", got)
	}
	if got := volumeListing(t, c, vol); got != want {
		t.Errorf("second restore differs\n--- want\n%s--- got\n%s", want, got)
	}
}

// TestVolumeKeepsRawNames backs up a volume whose names differ only in bytes
// that are not valid UTF-8 and restores it into a removed volume.
func TestVolumeKeepsRawNames(t *testing.T) {
	c := testClient(t)
	e := testEngine(t)
	ctx := context.Background()
	vol := testVolume(t, c)

	raw := `cd /data && printf e9 > "$(printf 'caf\351.txt')" && printf e8 > "$(printf 'caf\350.txt')" && ` +
		`ln -s "$(printf 'caf\351\377')" link`
	if err := runInVolume(ctx, c, vol, []string{"sh", "-c", raw}); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	want := rawVolumeListing(t, c, vol)
	for _, name := range []string{"./caf\xe9.txt regular file", "./caf\xe8.txt regular file", "./link -> caf\xe9\xff"} {
		if !strings.Contains(want, name) {
			t.Fatalf("fixture lacks %q:\n%q", name, want)
		}
	}

	snap, err := e.BackupVolume(ctx, vol)
	if err != nil {
		t.Fatalf("BackupVolume: %v", err)
	}
	if _, err := c.cli.VolumeRemove(ctx, vol, dockerclient.VolumeRemoveOptions{Force: true}); err != nil {
		t.Fatalf("remove volume: %v", err)
	}
	if _, err := e.RestoreVolume(ctx, snap.ID, vol); err != nil {
		t.Fatalf("RestoreVolume: %v", err)
	}
	if got := rawVolumeListing(t, c, vol); got != want {
		t.Errorf("restored volume differs\n--- want\n%q\n--- got\n%q", want, got)
	}
}

// TestVolumeKeepsSpecialFiles backs up a volume holding a fifo and both
// device kinds and restores it into a removed volume with type, mode, owner
// and device numbers.
func TestVolumeKeepsSpecialFiles(t *testing.T) {
	c := testClient(t)
	e := testEngine(t)
	ctx := context.Background()
	vol := testVolume(t, c)

	if err := runInVolume(ctx, c, vol, []string{"sh", "-c", "mknod /data/probe c 1 3 && rm /data/probe"}); err != nil {
		t.Skipf("no privilege to create device nodes in a container: %v", err)
	}
	fixture := "cd /data && mkfifo -m 640 pipe && mknod -m 666 null c 1 3 && mknod -m 660 loop b 7 5 && " +
		"chown 1000:1000 pipe null loop && echo x > file"
	if err := runInVolume(ctx, c, vol, []string{"sh", "-c", fixture}); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	const specials = "cd /data && stat -c '%n %F %a %u:%g %t,%T' pipe null loop file"
	want := runListing(t, c, vol, specials)
	for _, line := range []string{"pipe fifo 640 1000:1000", "null character special file 666 1000:1000 1,3",
		"loop block special file 660 1000:1000 7,5"} {
		if !strings.Contains(want, line) {
			t.Fatalf("fixture lacks %q:\n%s", line, want)
		}
	}

	snap, err := e.BackupVolume(ctx, vol)
	if err != nil {
		t.Fatalf("BackupVolume: %v", err)
	}
	if snap.Stats.Skipped != 0 {
		t.Errorf("the backup skipped %d entries, want 0", snap.Stats.Skipped)
	}
	if _, err := c.cli.VolumeRemove(ctx, vol, dockerclient.VolumeRemoveOptions{Force: true}); err != nil {
		t.Fatalf("remove volume: %v", err)
	}
	result, err := e.RestoreVolume(ctx, snap.ID, vol)
	if err != nil {
		t.Fatalf("RestoreVolume: %v", err)
	}
	if len(result.Skipped) != 0 {
		t.Errorf("the restore skipped %v", result.Skipped)
	}
	if got := runListing(t, c, vol, specials); got != want {
		t.Errorf("restored volume differs\n--- want\n%s--- got\n%s", want, got)
	}
}

// TestVolumeRestoresAfterARepack backs a volume up twice with one directory
// changed in between, forgets the first snapshot and prunes. The first backup
// stored the nodes of both directories in one tree pack and only one of them
// is still referenced, so the prune copies it into a new pack and deletes the
// old one. The second snapshot then restores into a volume that is gone.
func TestVolumeRestoresAfterARepack(t *testing.T) {
	c := testClient(t)
	onEachBackend(t, func(t *testing.T, e *Engine) {
		ctx := context.Background()
		vol := testVolume(t, c)
		inVolume := func(script string) {
			t.Helper()
			if err := runInVolume(ctx, c, vol, []string{"sh", "-c", script}); err != nil {
				t.Fatalf("%s: %v", script, err)
			}
		}

		inVolume(fixture + " && mkdir /data/keep && echo stays > /data/keep/k.txt")
		first, err := e.BackupVolume(ctx, vol)
		if err != nil {
			t.Fatalf("first BackupVolume: %v", err)
		}
		inVolume("echo changed > /data/d/a.txt && echo new > /data/d/n.txt && rm /data/soft")
		want := volumeListing(t, c, vol)
		second, err := e.BackupVolume(ctx, vol)
		if err != nil {
			t.Fatalf("second BackupVolume: %v", err)
		}

		if _, err := e.repo.Forget(
			ctx,
			ark.ForgetPolicy{},
			ark.SnapshotFilter{IDs: []ark.SnapshotID{first.ID}},
		); err != nil {
			t.Fatalf("Forget: %v", err)
		}
		pruned, err := e.repo.Prune(ctx)
		if err != nil {
			t.Fatalf("Prune: %v", err)
		}
		if pruned.BytesRepacked == 0 || pruned.PacksDeleted == 0 {
			t.Fatalf("Prune = %+v, want a pack repacked and the old one deleted", pruned)
		}
		if check, err := e.repo.Check(ctx); err != nil || len(check.Errors) != 0 {
			t.Fatalf("Check after the prune = %+v, %v", check, err)
		}

		if _, err := c.cli.VolumeRemove(ctx, vol, dockerclient.VolumeRemoveOptions{Force: true}); err != nil {
			t.Fatalf("remove volume: %v", err)
		}
		if _, err := e.RestoreVolume(ctx, second.ID, vol); err != nil {
			t.Fatalf("RestoreVolume into the removed volume: %v", err)
		}
		if got := volumeListing(t, c, vol); got != want {
			t.Errorf("restored volume differs\n--- want\n%s--- got\n%s", want, got)
		}
	})
}

func TestBackupVolumeNamesTheMissingVolume(t *testing.T) {
	testClient(t)
	e := testEngine(t)

	_, err := e.BackupVolume(context.Background(), "ark-test-does-not-exist")
	if err == nil || !strings.Contains(err.Error(), "ark-test-does-not-exist") {
		t.Errorf("got %v, want an error naming the volume", err)
	}
}

func TestRestoreVolumeRejectsAFileSnapshot(t *testing.T) {
	c := testClient(t)
	e := testEngine(t)
	ctx := context.Background()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := arkfs.Backup(ctx, e.repo, dir)
	if err != nil {
		t.Fatalf("arkfs.Backup: %v", err)
	}

	vol := testVolume(t, c)
	_, err = e.RestoreVolume(ctx, snap.ID, vol)
	if !errors.Is(err, ark.ErrIncompatibleSourceType) {
		t.Errorf("got %v, want ErrIncompatibleSourceType", err)
	}
}

// TestClearVolumeEmptiesEveryKindOfVolume clears an empty volume, one holding
// only dot files and one with a file, a dot file and a name that starts with
// two dots, and checks each ends up empty with the helper exiting 0. The
// last one holds more entries than fit on one command line.
func TestClearVolumeEmptiesEveryKindOfVolume(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	for name, setup := range map[string]string{
		"empty":    "true",
		"dot only": "touch /data/.a /data/.env && mkdir /data/.d && touch /data/.d/x",
		"mixed":    "touch /data/f /data/.a /data/..b && mkdir /data/d && touch /data/d/x",
		"many":     `cd /data && awk 'BEGIN { for (i = 0; i < 25000; i++) printf "%0120d\n", i }' | xargs touch`,
	} {
		t.Run(name, func(t *testing.T) {
			vol := testVolume(t, c)
			if err := runInVolume(ctx, c, vol, []string{"sh", "-c", setup}); err != nil {
				t.Fatalf("setup: %v", err)
			}
			if err := c.clearVolume(ctx, vol); err != nil {
				t.Fatalf("clearVolume: %v", err)
			}
			if got := strings.TrimSpace(runListing(t, c, vol, "ls -A /data")); got != "" {
				t.Errorf("volume still holds %q", got)
			}
		})
	}
}

func TestNewClientRefusesSSH(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	if _, err := NewClient("ssh://admin@db1"); err == nil || !strings.Contains(err.Error(), "ssh://") {
		t.Errorf("NewClient(ssh://) = %v, want a refusal naming ssh://", err)
	}
	if _, err := New(nil, WithDockerHost("SSH://admin@db1")); err == nil || !strings.Contains(err.Error(), "ssh://") {
		t.Errorf("New(WithDockerHost(ssh)) = %v, want a refusal naming ssh://", err)
	}
	t.Setenv("DOCKER_HOST", " ssh://admin@db1")
	if _, err := NewClient(""); err == nil || !strings.Contains(err.Error(), "ssh://") {
		t.Errorf("NewClient with DOCKER_HOST=ssh:// = %v, want a refusal naming ssh://", err)
	}
	for _, addr := range []string{"unix:///run/docker.sock", "tcp://127.0.0.1:2375"} {
		c, err := NewClient(addr)
		if err != nil {
			t.Errorf("NewClient(%q) = %v, want it accepted", addr, err)
			continue
		}
		c.Close()
	}
}

// TestVolumeKeepsItsRoot: the root directory of a volume, which belongs to
// the user its container runs as, comes back with its owner, mode and mtime
// in a volume the restore creates, so that user can still write to it. A
// restore of some paths leaves the root of the volume as the daemon made it.
func TestVolumeKeepsItsRoot(t *testing.T) {
	c := testClient(t)
	e := testEngine(t)
	ctx := context.Background()
	vol := testVolume(t, c)

	const root = "stat -c '%u:%g %a %Y' /data"
	const fixture = "echo content > /data/f && mkdir /data/d && echo more > /data/d/g && " +
		"chown 472:472 /data && chmod 0750 /data && touch -d '2001-02-03 04:05:06' /data"
	if err := runInVolume(ctx, c, vol, []string{"sh", "-c", fixture}); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	want := runListing(t, c, vol, root)
	if !strings.HasPrefix(want, "472:472 750 ") {
		t.Fatalf("the fixture root is %q", want)
	}
	snap, err := e.BackupVolume(ctx, vol)
	if err != nil {
		t.Fatalf("BackupVolume: %v", err)
	}

	fresh, some := vol+"-restored", vol+"-some"
	t.Cleanup(func() {
		for _, v := range []string{fresh, some} {
			c.cli.VolumeRemove(context.Background(), v, dockerclient.VolumeRemoveOptions{Force: true})
		}
	})
	if _, err := e.RestoreVolume(ctx, snap.ID, fresh); err != nil {
		t.Fatalf("RestoreVolume: %v", err)
	}
	if got := runListing(t, c, fresh, root); got != want {
		t.Errorf("the root of the restored volume is %q, want %q", got, want)
	}
	asUser := c.helperConfig("sh", "-c", "touch /data/written && cat /data/d/g")
	asUser.User = "472:472"
	if out, err := c.runContainer(ctx, asUser, volumeMount(fresh)); err != nil || out != "more\n" {
		t.Errorf("uid 472 in the restored volume: %q, %v, want it to write and read", out, err)
	}

	if _, err := e.RestoreVolume(ctx, snap.ID, some, WithRestoreOptions(ark.WithRestorePaths("d"))); err != nil {
		t.Fatalf("RestoreVolume of a path: %v", err)
	}
	if got := runListing(t, c, some, "ls /data && "+root); !strings.HasPrefix(got, "d\n0:0 755 ") {
		t.Errorf("a volume restored from the path d holds, with its root, %q, want d and 0:0 755", got)
	}
}

func TestNilLoggerMeansNoLogging(t *testing.T) {
	e := testEngineOn(t, arkmem.New(), WithLogger(nil))
	if e.logger == nil {
		t.Fatal("WithLogger(nil) left the engine without a logger")
	}
}
