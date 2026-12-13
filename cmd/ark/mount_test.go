//go:build !(linux && (386 || arm || mips || mipsle))

package main

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"

	ark "github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkdocker"
	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/cmd/ark/internal/out"
)

func TestFillAttrBlocksFollowSize(t *testing.T) {
	fsys := fstest.MapFS{
		"f":   {Data: make([]byte, 1000)},
		"b":   {Data: make([]byte, 512)},
		"e":   {},
		"l":   {Data: []byte("0123456789"), Mode: fs.ModeSymlink},
		"dir": {Mode: fs.ModeDir},
	}
	for name, want := range map[string]uint64{"f": 2, "b": 1, "e": 0, "l": 1, "dir": 0} {
		info, err := fs.Lstat(fsys, name)
		if err != nil {
			t.Fatal(err)
		}
		var a fuse.Attr
		fillAttr(&a, info, 1)
		if a.Blocks != want || a.Nlink != 1 || a.Blksize != 4096 {
			t.Errorf("%s: blocks %d nlink %d blksize %d, want %d, 1 and 4096",
				name, a.Blocks, a.Nlink, a.Blksize, want)
		}
	}
}

func TestBuildLayout(t *testing.T) {
	at := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	sec := out.TimeLong(at)
	file := func(id, name, host string, d time.Duration, tags ...string) *ark.Snapshot {
		return &ark.Snapshot{
			ID: ark.SnapshotID(
				id,
			),
			SourceType: ark.SourceTypeFile,
			SourceName: name,
			Host:       host,
			Tags:       tags,
			CreatedAt:  at.Add(d),
		}
	}
	snaps := []*ark.Snapshot{
		file("aaaaaaaa11", "/home", "", 500*time.Millisecond, "a/b", "x", "a_b"),
		file("aaaaaaaa22", "/home", "", 0, "x", "x"),
		file("bbbbbbbb33", "/home", "h2", time.Hour),
		file("cccccccc44", "/home/alex", "", 2*time.Hour),
		file("dddddddd55", "/home/latest", "", 0),
		file("eeeeeeee66", "/home/"+sec, "", 0),
		file("ffffffff77", "/.cfg", "", 0),
		file("gggggggg88", "home", "", 0),
		file("hhhhhhhh99", "/home", "_", 0),
		{ID: "44444444bb", SourceType: "files", SourceName: "n", Host: "h", CreatedAt: at},
		{ID: "1111111188", SourceType: arkdocker.SourceTypeDockerVolume, SourceName: "pg", Host: "h", CreatedAt: at},
		{ID: "2222222299", SourceType: ark.SourceTypeStream, SourceName: "db/dump", Host: "h", CreatedAt: at},
		{ID: "33333333aa", SourceType: "custom/x", SourceName: "n", Host: "h", CreatedAt: at},
	}
	root := buildLayout(snaps)

	if got := keys(root.dirs); !slices.Equal(got, []string{"ids", "sources", "tags"}) {
		t.Errorf("root = %v, want ids, sources, tags only", got)
	}
	ids := root.dirs["ids"].snaps
	if len(ids) != len(snaps) || ids["aaaaaaaa11"] != "aaaaaaaa11" || ids["bbbbbbbb"] != "bbbbbbbb33" {
		t.Errorf("ids = %v, want full IDs for the shared prefix and a short one otherwise", ids)
	}
	sources := root.dirs["sources"]
	if got := keys(sources.dirs); !slices.Equal(
		got,
		[]string{"custom_xs", "docker-volumes", "files", "filess", "streams"},
	) {
		t.Errorf("sources = %v", got)
	}
	files := sources.dirs["files"]
	if got := keys(files.dirs); !slices.Equal(got, []string{"_", "__", "h2"}) {
		t.Errorf("files hosts = %v, want _ for the empty host, __ for host _ and h2", got)
	}
	if files.dirs["__"].dirs["home"].snaps[sec] != "hhhhhhhh99" {
		t.Errorf("files/__ = %v, want host _'s /home", keys(files.dirs["__"].dirs))
	}
	if got := sources.dirs["filess"].dirs["h"].dirs["n"]; got == nil || got.snaps[sec] != "44444444bb" {
		t.Errorf("filess = %v, want the type named files", keys(sources.dirs["filess"].dirs))
	}
	if got := files.dirs["_"].dirs["home-1"]; got == nil || got.snaps[sec] != "gggggggg88" {
		t.Errorf("files/_ = %v, want home-1 for the relative source home", keys(files.dirs["_"].dirs))
	}
	home := files.dirs["_"].dirs["home"]
	if home == nil {
		t.Fatalf("files/_ = %v, want home", keys(files.dirs["_"].dirs))
	}
	if home.snaps[sec] != "aaaaaaaa22" || home.snaps[sec+"-1"] != "aaaaaaaa11" || len(home.snaps) != 2 {
		t.Errorf("home times = %v, want the two /home snapshots of the empty host, same second suffixed", home.snaps)
	}
	if home.links["latest"] != sec+"-1" {
		t.Errorf("home latest = %q, want %q (h2's newer /home is another series)", home.links["latest"], sec+"-1")
	}
	if got := keys(home.dirs); !slices.Equal(got, []string{"_" + sec, "_latest", "alex"}) {
		t.Errorf("home dirs = %v, want alex and the time and latest names marked with _", got)
	}
	if alex := home.dirs["alex"]; alex.links["latest"] == "" || len(alex.snaps) != 1 {
		t.Errorf("home/alex = %v, %v, want one snapshot and latest", alex.snaps, alex.links)
	}
	if got := files.dirs["h2"].dirs["home"].links["latest"]; got != out.TimeLong(at.Add(time.Hour)) {
		t.Errorf("h2/home latest = %q", got)
	}
	if files.dirs["_"].dirs["_.cfg"] == nil {
		t.Errorf("files/_ = %v, want _.cfg for /.cfg", keys(files.dirs["_"].dirs))
	}
	if sources.dirs["docker-volumes"].dirs["h"].dirs["pg"].links["latest"] != sec {
		t.Error("docker-volumes/h/pg has no latest")
	}
	if sources.dirs["streams"].dirs["h"].dirs["db"].dirs["dump"].links["latest"] != sec {
		t.Error("streams/h/db/dump has no latest")
	}
	if !root.time.Equal(at.Add(2*time.Hour)) || !home.time.Equal(at.Add(2*time.Hour)) {
		t.Errorf("dir times = %v, %v, want the newest snapshot below", root.time, home.time)
	}

	tags := root.dirs["tags"].dirs
	if got := keys(tags); !slices.Equal(got, []string{"a_b", "a_b-1", "x"}) {
		t.Errorf("tags = %v, want a_b for itself and a_b-1 for a/b", got)
	}
	if len(tags["a_b"].snaps) != 1 || len(tags["a_b-1"].snaps) != 1 {
		t.Errorf(
			"tags/a_b = %v, tags/a_b-1 = %v, want the snapshot once in each",
			tags["a_b"].snaps,
			tags["a_b-1"].snaps,
		)
	}
	if len(tags["x"].snaps) != 2 {
		t.Errorf("tags/x = %v, want each snapshot once", tags["x"].snaps)
	}
	if len(tags["x"].links) != 0 {
		t.Errorf("tags/x links = %v, want latest only per source", tags["x"].links)
	}
}

func keys[V any](m map[string]V) []string {
	return slices.Sorted(func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	})
}

func TestMountRefusesNestedRepository(t *testing.T) {
	repo := initRepo(t)
	inside := filepath.Join(repo, "mnt")
	if err := os.Mkdir(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	if code, _ := runCapture(t, "-r", repo, "mount", inside); code != 2 {
		t.Errorf("mountpoint inside the repository: exit %d, want 2", code)
	}
	if code, _ := runCapture(t, "-r", repo, "mount", filepath.Dir(repo)); code != 2 {
		t.Errorf("repository inside the mountpoint: exit %d, want 2", code)
	}
	if code, _ := runCapture(t, "-r", repo, "mount", filepath.Join(t.TempDir(), "missing")); code != 1 {
		t.Errorf("missing mountpoint: exit %d, want 1", code)
	}
}

// TestMountRefusesARegularFile: a file as mountpoint exits 1 before anything
// is mounted; a symlink to a directory stays a mountpoint.
func TestMountRefusesARegularFile(t *testing.T) {
	mountable(t)
	repo := initRepo(t)
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _ := runCapture(t, "-r", repo, "mount", file); code != 1 {
		t.Errorf("regular file as mountpoint: exit %d, want 1", code)
	}
	info, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(info), file) {
		_ = exec.Command("fusermount3", "-u", file).Run()
		t.Errorf("a mount is left on %s", file)
	}
}

// mountable skips the test where no FUSE mount can be made.
func mountable(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("FUSE tests run on Linux")
	}
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skip("no /dev/fuse")
	}
	if _, err := exec.LookPath("fusermount3"); err != nil {
		if _, err := exec.LookPath("fusermount"); err != nil {
			t.Skip("no fusermount")
		}
	}
}

// startMount runs ark mount on mnt and returns once the layout is served.
// The channel yields the exit code.
func startMount(t *testing.T, mnt string) <-chan int {
	t.Helper()
	done := make(chan int, 1)
	go func() { done <- run([]string{"ark", "mount", mnt}) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(mnt, "ids")); err == nil {
			return done
		}
		select {
		case code := <-done:
			t.Fatalf("mount exited %d before serving", code)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("mount not served after 10s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// interrupt sends SIGINT, as Ctrl-C does, and returns the exit code.
func interrupt(t *testing.T, done <-chan int) int {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		return code
	case <-time.After(15 * time.Second):
		t.Fatal("mount did not exit after SIGINT")
		return -1
	}
}

func TestMount(t *testing.T) {
	mountable(t)
	repo := initRepo(t)
	t.Setenv("ARK_REPOSITORY", repo)
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "dir"), 0o750); err != nil {
		t.Fatal(err)
	}
	content := []byte("hello from the snapshot\n")
	if err := os.WriteFile(filepath.Join(src, "dir", "file.txt"), content, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(src, "dir", "file.txt"), filepath.Join(src, "hard.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dir/file.txt", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(src, "dir", "file.txt"), mtime, mtime); err != nil {
		t.Fatal(err)
	}
	code, stdout := runCapture(t, "--json", "backup", "--source", "app/data", "--host", "h1", "-t", ".t", src)
	var snap struct {
		ID        string    `json:"id"`
		CreatedAt time.Time `json:"created_at"`
	}
	if code != 0 || json.Unmarshal([]byte(stdout), &snap) != nil {
		t.Fatalf("backup: exit %d, %q", code, stdout)
	}

	mnt := t.TempDir()
	done := startMount(t, mnt)
	when := out.TimeLong(snap.CreatedAt)
	for _, dir := range []string{
		filepath.Join("ids", out.ShortID(ark.SnapshotID(snap.ID))),
		filepath.Join("sources", "files", "h1", "app", "data", when),
		filepath.Join("sources", "files", "h1", "app", "data", "latest"),
		filepath.Join("tags", "_.t", when),
	} {
		got, err := os.ReadFile(filepath.Join(mnt, dir, "dir", "file.txt"))
		if err != nil || string(got) != string(content) {
			t.Errorf("%s/dir/file.txt = %q, %v", dir, got, err)
		}
	}
	snapDir := filepath.Join(mnt, "ids", out.ShortID(ark.SnapshotID(snap.ID)))
	if entries, err := os.ReadDir(snapDir); err != nil || len(entries) != 3 {
		t.Errorf("snapshot root lists %v, %v; want dir, hard.txt, link", entries, err)
	}
	latest := filepath.Join(mnt, "sources", "files", "h1", "app", "data", "latest")
	if target, err := os.Readlink(latest); err != nil || target != when {
		t.Errorf("latest -> %q, %v; want %q", target, err, when)
	}
	if target, err := os.Readlink(filepath.Join(snapDir, "link")); err != nil || target != "dir/file.txt" {
		t.Errorf("link -> %q, %v", target, err)
	}
	fi, err := os.Stat(filepath.Join(snapDir, "dir", "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode() != 0o640 || fi.Size() != int64(len(content)) || !fi.ModTime().Equal(mtime) {
		t.Errorf("stat = %v %d %v, want -rw-r----- %d %v", fi.Mode(), fi.Size(), fi.ModTime(), len(content), mtime)
	}
	hard, err := os.Stat(filepath.Join(snapDir, "hard.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(fi, hard) {
		t.Error("hardlink and its target have different inodes")
	}
	if err := os.WriteFile(filepath.Join(snapDir, "new"), nil, 0o644); err == nil {
		t.Error("write into the mount succeeded")
	}

	if code := interrupt(t, done); code != 0 {
		t.Errorf("exit after SIGINT = %d, want 0", code)
	}
	if _, err := os.Stat(filepath.Join(mnt, "ids")); !os.IsNotExist(err) {
		t.Errorf("mountpoint still served after exit: %v", err)
	}
}

func TestMountBusyKeepsServing(t *testing.T) {
	mountable(t)
	repo := initRepo(t)
	t.Setenv("ARK_REPOSITORY", repo)
	if code, _ := runCapture(t, "backup", "--source", "n", t.TempDir()); code != 0 {
		t.Fatalf("backup exit %d", code)
	}
	mnt := t.TempDir()
	done := startMount(t, mnt)
	t.Cleanup(func() {
		for _, cmd := range []string{"fusermount3", "fusermount"} {
			if exec.Command(cmd, "-u", mnt).Run() == nil {
				break
			}
		}
	})
	f, err := os.Open(filepath.Join(mnt, "ids"))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		t.Fatalf("exit %d while the mount is busy, want it to keep serving", code)
	case <-time.After(time.Second):
	}
	if _, err := os.ReadDir(filepath.Join(mnt, "ids")); err != nil {
		t.Errorf("busy mount stopped serving: %v", err)
	}
	_ = f.Close()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit after the mount was released = %d, want 0", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("mount did not exit after it was released")
	}
}

func TestMountBusySecondInterruptQuits(t *testing.T) {
	mountable(t)
	repo := initRepo(t)
	t.Setenv("ARK_REPOSITORY", repo)
	if code, _ := runCapture(t, "backup", "--source", "n", t.TempDir()); code != 0 {
		t.Fatalf("backup exit %d", code)
	}
	mnt := t.TempDir()
	done := startMount(t, mnt)
	f, err := os.Open(filepath.Join(mnt, "ids"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = f.Close()
		for _, cmd := range []string{"fusermount3", "fusermount"} {
			if exec.Command(cmd, "-u", mnt).Run() == nil {
				break
			}
		}
	})
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		t.Fatalf("exit %d after the first SIGINT while busy, want it to keep serving", code)
	case <-time.After(time.Second):
	}
	if code := interrupt(t, done); code != 1 {
		t.Errorf("exit after quitting a busy mount = %d, want 1", code)
	}
	locks, err := os.ReadDir(filepath.Join(repo, "locks"))
	if err != nil {
		t.Fatal(err)
	}
	if len(locks) != 0 {
		t.Errorf("locks left after quitting: %v", locks)
	}
}

// linkSource holds a file and a hardlink to it stored with other metadata,
// as a tar stream can.
type linkSource struct{}

func (linkSource) Meta() ark.SourceMeta {
	return ark.SourceMeta{Name: "links", Type: ark.SourceTypeFile}
}

func (linkSource) Walk(_ context.Context, fn ark.WalkFunc) error {
	body := strings.Repeat("x", 600)
	mtime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	err := fn(ark.FileInfo{Path: "a", Size: 600, Mode: 0o644, UID: 1000, ModTime: mtime, Type: ark.FileTypeRegular},
		func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil })
	if err != nil {
		return err
	}
	return fn(
		ark.FileInfo{Path: "b", Mode: 0o600, ModTime: mtime.Add(time.Hour), Type: ark.FileTypeHardlink, LinkDest: "a"},
		nil,
	)
}

func TestMountAttributes(t *testing.T) {
	mountable(t)
	repo := initRepo(t)
	t.Setenv("ARK_REPOSITORY", repo)
	b, err := arklocal.New(repo)
	if err != nil {
		t.Fatal(err)
	}
	r, err := ark.Open(context.Background(), b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	snap, err := r.Backup(context.Background(), linkSource{})
	r.Close()
	if err != nil {
		t.Fatal(err)
	}

	mnt := t.TempDir()
	done := startMount(t, mnt)
	defer func() {
		if code := interrupt(t, done); code != 0 {
			t.Errorf("exit after SIGINT = %d, want 0", code)
		}
	}()
	snapDir := filepath.Join(mnt, "ids", out.ShortID(snap.ID))
	var st [2]syscall.Stat_t
	for i, name := range []string{"b", "a"} {
		if err := syscall.Stat(filepath.Join(snapDir, name), &st[i]); err != nil {
			t.Fatal(err)
		}
	}
	for i, s := range st {
		if s.Ino != st[0].Ino || s.Mode&0o777 != 0o644 || s.Uid != 1000 || s.Blocks == 0 {
			t.Errorf("stat %d: ino %d mode %o uid %d blocks %d, want ino %d, the target's 644 and uid 1000, blocks",
				i, s.Ino, s.Mode&0o777, s.Uid, s.Blocks, st[0].Ino)
		}
	}
	for _, dir := range []string{mnt, filepath.Join(mnt, "ids"), snapDir} {
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		nlink := fi.Sys().(*syscall.Stat_t).Nlink
		if d := fi.ModTime().Sub(snap.CreatedAt); d < -time.Second || d > time.Second || nlink != 1 {
			t.Errorf("%s: mtime %v nlink %d, want the snapshot time %v and 1", dir, fi.ModTime(), nlink, snap.CreatedAt)
		}
	}
}

// TestSnapshotThatDoesNotOpenKeepsItsDirectory: the layout lists a snapshot
// whose manifest or root node cannot be read, so its directory answers a stat
// with the attributes of a snapshot without a stored root instead of an error.
func TestSnapshotThatDoesNotOpenKeepsItsDirectory(t *testing.T) {
	b, err := arklocal.New(initRepo(t))
	if err != nil {
		t.Fatal(err)
	}
	r, err := ark.Open(context.Background(), b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	rd, err := r.OpenReader(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()

	created := time.Unix(1_700_000_000, 0)
	missing := &lazyFS{rd: rd, id: ark.SnapshotID(strings.Repeat("0", 32)), created: created}
	n := &snapNode{snap: missing, name: ".", root: 7}
	var attr fuse.AttrOut
	if errno := n.Getattr(context.Background(), nil, &attr); errno != 0 {
		t.Fatalf("Getattr = %v, want the fallback attributes", errno)
	}
	if attr.Mode != syscall.S_IFDIR|0o755 || attr.Ino != 7 || attr.Mtime != uint64(created.Unix()) {
		t.Errorf("mode %o ino %d mtime %d, want a directory 755, ino 7 and mtime %d",
			attr.Mode, attr.Ino, attr.Mtime, created.Unix())
	}
	if size, errno := n.Listxattr(context.Background(), nil); size != 0 || errno != 0 {
		t.Errorf("Listxattr = %d, %v, want an empty list", size, errno)
	}
	if _, errno := n.Getxattr(context.Background(), "user.ark", nil); errno != syscall.Errno(fuse.ENOATTR) {
		t.Errorf("Getxattr = %v, want ENOATTR", errno)
	}
	below := &snapNode{snap: missing, name: "f", root: 7}
	if errno := below.Getattr(context.Background(), nil, &attr); errno == 0 {
		t.Error("Getattr below a snapshot that does not open = 0, want an error")
	}
	if _, errno := below.Listxattr(context.Background(), nil); errno == 0 {
		t.Error("Listxattr below a snapshot that does not open = 0, want an error")
	}
}

func TestXattrReplyRefusesWhatLinuxCannotRead(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the limit is Linux's")
	}
	for _, size := range []int{0, 1 << 20} {
		if n, errno := xattrReply(make([]byte, size), make([]byte, xattrSizeMax+1)); n != 0 || errno != syscall.E2BIG {
			t.Errorf("buffer of %d: %d, %v, want E2BIG", size, n, errno)
		}
	}
	if n, errno := xattrReply(nil, make([]byte, xattrSizeMax)); n != xattrSizeMax || errno != syscall.ERANGE {
		t.Errorf("a value of the limit: %d, %v, want its length and ERANGE", n, errno)
	}
}

// pipeSource holds a file, a fifo and the two device kinds.
type pipeSource struct{}

func (pipeSource) Meta() ark.SourceMeta {
	return ark.SourceMeta{Name: "pipes", Type: ark.SourceTypeFile}
}

func (pipeSource) Walk(_ context.Context, fn ark.WalkFunc) error {
	mtime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, fi := range []ark.FileInfo{
		{Path: "pipe", Mode: 0o640, Type: ark.FileTypeFifo},
		{Path: "null", Mode: 0o666, Type: ark.FileTypeCharDevice, DevMajor: 1, DevMinor: 3},
		{Path: "loop", Mode: 0o660, Type: ark.FileTypeBlockDevice, DevMajor: 7, DevMinor: 5},
	} {
		fi.ModTime = mtime
		if err := fn(fi, nil); err != nil {
			return err
		}
	}
	return nil
}

func TestMountListsSpecialFiles(t *testing.T) {
	mountable(t)
	repo := initRepo(t)
	t.Setenv("ARK_REPOSITORY", repo)
	b, err := arklocal.New(repo)
	if err != nil {
		t.Fatal(err)
	}
	r, err := ark.Open(context.Background(), b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	snap, err := r.Backup(context.Background(), pipeSource{})
	r.Close()
	if err != nil {
		t.Fatal(err)
	}

	mnt := t.TempDir()
	done := startMount(t, mnt)
	defer func() {
		if code := interrupt(t, done); code != 0 {
			t.Errorf("exit after SIGINT = %d, want 0", code)
		}
	}()
	snapDir := filepath.Join(mnt, "ids", out.ShortID(snap.ID))
	for _, c := range []struct {
		name         string
		typ          uint32
		major, minor uint32
	}{
		{"pipe", syscall.S_IFIFO, 0, 0},
		{"null", syscall.S_IFCHR, 1, 3},
		{"loop", syscall.S_IFBLK, 7, 5},
	} {
		var st syscall.Stat_t
		if err := syscall.Stat(filepath.Join(snapDir, c.name), &st); err != nil {
			t.Fatal(err)
		}
		rdev := uint64(st.Rdev) //nolint:unconvert // uint32 on 32-bit targets
		mode := uint32(st.Mode) //nolint:unconvert // uint16 on darwin
		if mode&syscall.S_IFMT != c.typ || unix.Major(rdev) != c.major || unix.Minor(rdev) != c.minor {
			t.Errorf("%s: mode %o rdev %d:%d, want type %o and %d:%d",
				c.name, st.Mode, unix.Major(rdev), unix.Minor(rdev), c.typ, c.major, c.minor)
		}
		if c.typ == syscall.S_IFIFO {
			continue
		}
		if f, err := os.Open(filepath.Join(snapDir, c.name)); err == nil {
			if n, _ := f.Read(make([]byte, 1)); n != 0 {
				t.Errorf("%s: read %d bytes through the mount", c.name, n)
			}
			f.Close()
		}
	}
}

func TestRdevRefusesANumberFUSECannotCarry(t *testing.T) {
	if got, want := rdev(1, 3), uint32(unix.Mkdev(1, 3)); got != want || got == 0 {
		t.Errorf("rdev(1, 3) = %#x, want %#x", got, want)
	}
	if got := rdev(5000, 1); got != 0 {
		t.Errorf("rdev(5000, 1) = %#x, want 0", got)
	}
}

// rawName is a name whose bytes are not valid UTF-8.
const rawName = "caf\xe9.txt"

var byteXattrs = map[string][]byte{"user.ark": []byte("value"), "user.bin": {0x00, 0xff}}

// byteSource holds a file under rawName with xattrs and a hardlink to it.
type byteSource struct{}

func (byteSource) Meta() ark.SourceMeta {
	return ark.SourceMeta{Name: "bytes", Type: ark.SourceTypeFile}
}

func (byteSource) Walk(_ context.Context, fn ark.WalkFunc) error {
	mtime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	info := ark.FileInfo{
		Path: rawName, Size: 5, Mode: 0o644, ModTime: mtime, Type: ark.FileTypeRegular, Xattrs: byteXattrs,
	}
	err := fn(info,
		func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("bytes")), nil })
	if err != nil {
		return err
	}
	hard := ark.FileInfo{Path: "hard", Mode: 0o644, ModTime: mtime, Type: ark.FileTypeHardlink, LinkDest: rawName}
	return fn(hard, nil)
}

func backupBytes(t *testing.T, repo string) (*ark.Repository, *ark.Snapshot) {
	t.Helper()
	b, err := arklocal.New(repo)
	if err != nil {
		t.Fatal(err)
	}
	r, err := ark.Open(context.Background(), b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	snap, err := r.Backup(context.Background(), byteSource{})
	if err != nil {
		r.Close()
		t.Fatal(err)
	}
	return r, snap
}

// wantXattrNames is the NUL-terminated list listxattr returns.
const wantXattrNames = "user.ark\x00user.bin\x00"

func TestSnapNodeServesByteNamesAndXattrs(t *testing.T) {
	r, snap := backupBytes(t, initRepo(t))
	defer r.Close()
	rd, err := r.OpenReader(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	fsys := &lazyFS{rd: rd, id: snap.ID}
	ctx := context.Background()

	ds, errno := (&snapNode{snap: fsys, name: ".", root: 7}).Readdir(ctx)
	if errno != 0 {
		t.Fatalf("Readdir = %v", errno)
	}
	var names []string
	for ds.HasNext() {
		e, _ := ds.Next()
		names = append(names, e.Name)
	}
	if !slices.Equal(names, []string{rawName, "hard"}) && !slices.Equal(names, []string{"hard", rawName}) {
		t.Errorf("Readdir = %q, want %q and hard", names, rawName)
	}

	for _, name := range []string{rawName, "hard"} {
		n := &snapNode{snap: fsys, name: name, root: 7}
		var attr fuse.AttrOut
		if errno := n.Getattr(ctx, nil, &attr); errno != 0 || attr.Size != 5 {
			t.Errorf("%q: Getattr = %v, size %d, want 5", name, errno, attr.Size)
		}
		fh, _, errno := n.Open(ctx, 0)
		if errno != 0 {
			t.Fatalf("%q: Open = %v", name, errno)
		}
		res, errno := fh.(*snapFile).Read(ctx, make([]byte, 16), 0)
		if b, _ := res.Bytes(nil); errno != 0 || string(b) != "bytes" {
			t.Errorf("%q: Read = %q, %v", name, b, errno)
		}
		fh.(*snapFile).Release(ctx)

		for attrName, want := range byteXattrs {
			if size, errno := n.Getxattr(ctx, attrName, nil); errno != syscall.ERANGE || size != uint32(len(want)) {
				t.Errorf("%q: Getxattr(%s, nil) = %d, %v, want %d, ERANGE", name, attrName, size, errno, len(want))
			}
			buf := make([]byte, 16)
			size, errno := n.Getxattr(ctx, attrName, buf)
			if errno != 0 || string(buf[:size]) != string(want) {
				t.Errorf("%q: Getxattr(%s) = %q, %v, want %q", name, attrName, buf[:size], errno, want)
			}
		}
		if _, errno := n.Getxattr(ctx, "user.none", make([]byte, 16)); errno != syscall.Errno(fuse.ENOATTR) {
			t.Errorf("%q: Getxattr(user.none) = %v, want ENOATTR", name, errno)
		}
		buf := make([]byte, 64)
		size, errno := n.Listxattr(ctx, buf)
		if errno != 0 || string(buf[:size]) != wantXattrNames {
			t.Errorf("%q: Listxattr = %q, %v, want %q", name, buf[:size], errno, wantXattrNames)
		}
		if size, errno := n.Listxattr(ctx, nil); errno != syscall.ERANGE || size != uint32(len(wantXattrNames)) {
			t.Errorf("%q: Listxattr(nil) = %d, %v, want %d, ERANGE", name, size, errno, len(wantXattrNames))
		}
	}
}

func TestMountServesByteNamesAndXattrs(t *testing.T) {
	mountable(t)
	repo := initRepo(t)
	t.Setenv("ARK_REPOSITORY", repo)
	r, snap := backupBytes(t, repo)
	r.Close()

	mnt := t.TempDir()
	done := startMount(t, mnt)
	defer func() {
		if code := interrupt(t, done); code != 0 {
			t.Errorf("exit after SIGINT = %d, want 0", code)
		}
	}()
	snapDir := filepath.Join(mnt, "ids", out.ShortID(snap.ID))
	entries, err := os.ReadDir(snapDir)
	if err != nil || len(entries) != 2 || entries[0].Name() != rawName {
		t.Errorf("ReadDir = %v, %v; want %q and hard", entries, err, rawName)
	}
	file := filepath.Join(snapDir, rawName)
	if got, err := os.ReadFile(file); err != nil || string(got) != "bytes" {
		t.Errorf("ReadFile = %q, %v", got, err)
	}
	buf := make([]byte, 64)
	for name, want := range byteXattrs {
		n, err := unix.Getxattr(file, name, buf)
		if err != nil || string(buf[:n]) != string(want) {
			t.Errorf("getxattr %s = %q, %v; want %q", name, buf[:max(n, 0)], err, want)
		}
	}
	if n, err := unix.Listxattr(file, buf); err != nil || string(buf[:n]) != wantXattrNames {
		t.Errorf("listxattr = %q, %v; want %q", buf[:max(n, 0)], err, wantXattrNames)
	}
	if err := unix.Setxattr(file, "user.new", []byte("x"), 0); err != unix.EROFS && err != unix.ENOTSUP {
		t.Errorf("setxattr = %v, want EROFS or ENOTSUP", err)
	}
}
