#!/usr/bin/env sh
# Mounts a local repository with two snapshots and checks the mount against
# ark restore: every snapshot's tree, mode, size and mtime, a read of a large
# file at a random offset, the sources/ and tags/ layout with latest,
# that SIGINT and SIGHUP unmount and leave no lock behind, and that a second
# SIGINT quits a busy mount and a second SIGHUP does not. Linux only; needs
# go, fuse3 (fusermount3) and /dev/fuse. Run from anywhere.
set -eu

root=$(cd "$(dirname "$0")/../../.." && pwd)
tmp=$(mktemp -d)
mnt="$tmp/mnt"
pid=
cleanup() {
	if [ -n "$pid" ]; then stop TERM || true; fi
	exec 3<&- || true
	fusermount3 -u "$mnt" 2>/dev/null || true
	rm -rf "$tmp" || true
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# stop sends signal $1 to ark mount and sets code to its exit code. After 15 s
# it kills ark and sets code to "timeout" instead. Not for $(...): only this
# shell can reap ark.
stop() {
	kill -"$1" "$pid" 2>/dev/null || true
	i=0
	while kill -0 "$pid" 2>/dev/null; do
		i=$((i + 1))
		if [ "$i" -gt 150 ]; then
			kill -KILL "$pid" 2>/dev/null || true
			wait "$pid" 2>/dev/null || true
			pid=
			code=timeout
			return
		fi
		sleep 0.1
	done
	code=0
	wait "$pid" || code=$?
	pid=
}

# start runs ark mount in the background and waits until it serves.
start() {
	"$ark" -r "$repo" mount "$mnt" &
	pid=$!
	i=0
	until mountpoint -q "$mnt" && [ -d "$mnt/ids" ]; do
		i=$((i + 1))
		if [ "$i" -gt 300 ] || ! kill -0 "$pid" 2>/dev/null; then
			echo "FAIL: mount did not come up" >&2
			exit 1
		fi
		sleep 0.1
	done
}

ark="$tmp/ark"
(cd "$root" && CGO_ENABLED=0 go build -o "$ark" ./cmd/ark)

unset ARK_REPOSITORY ARK_INSECURE_NO_PASSWORD ARK_PASSWORD_FILE ARK_PASSWORD_COMMAND
export ARK_PASSWORD=mount-password
repo="$tmp/repo"
src="$tmp/src"

mkdir -p "$src/dir/sub" "$mnt"
printf 'hello\n' > "$src/a.txt"
printf 'secret\n' > "$src/dir/private"
chmod 600 "$src/dir/private"
head -c 33554432 /dev/urandom > "$src/dir/big.bin"
ln -s ../a.txt "$src/dir/link"
ln "$src/a.txt" "$src/dir/hardlink"
mkfifo "$src/dir/pipe"
: > "$src/dir/sub/empty"
chmod 750 "$src/dir/sub" "$src"
touch -d '2026-01-02 03:04:05.123456789' "$src/a.txt" "$src/dir/sub" "$src"

"$ark" -r "$repo" init > /dev/null
"$ark" -q -r "$repo" backup --source /data/src --host h --tag t "$src" > /dev/null

printf 'changed\n' >> "$src/dir/private"
rm "$src/dir/sub/empty"
printf 'new\n' > "$src/new.txt"
"$ark" -q -r "$repo" backup --source /data/src --host h --tag t "$src" > /dev/null

start

# meta prints path, type, mode, size (regular files only) and mtime of every
# entry below $1 and of $1 itself, the root directory of the snapshot, sorted
# by path. The mtime of a symlink is its own, not its target's.
meta() {
	(cd "$1" && find . -type f -printf '%p %y %m %s %T@\n' -o -printf '%p %y %m %T@\n' | sort)
}

fail=0
bad() {
	echo "FAIL: $*" >&2
	fail=$((fail + 1))
}

n=0
for id in $(cd "$mnt/ids" && ls); do
	n=$((n + 1))
	before=$fail
	out="$tmp/restore-$id"
	if ! "$ark" -q -r "$repo" restore "$id" "$out" > /dev/null; then
		bad "snapshot $id: restore failed"
		continue
	fi
	snap="$mnt/ids/$id"
	diff -r -x pipe "$snap" "$out" || bad "snapshot $id: mounted tree differs from the restore"
	meta "$snap" > "$tmp/meta-mount"
	meta "$out" > "$tmp/meta-restore"
	diff "$tmp/meta-mount" "$tmp/meta-restore" || bad "snapshot $id: stat differs between mount and restore"

	size=$(stat -c %s "$out/dir/big.bin")
	off=$(($(od -An -N4 -tu4 /dev/urandom) % (size - 1048576)))
	if dd if="$snap/dir/big.bin" of="$tmp/part-mount" bs=65536 skip="$off" count=1048576 \
		iflag=skip_bytes,count_bytes status=none; then
		dd if="$out/dir/big.bin" of="$tmp/part-restore" bs=65536 skip="$off" count=1048576 \
			iflag=skip_bytes,count_bytes status=none
		cmp "$tmp/part-mount" "$tmp/part-restore" || bad "snapshot $id: 1 MiB read at offset $off differs"
	else
		bad "snapshot $id: reading the mount at offset $off failed"
	fi
	if [ "$fail" = "$before" ]; then echo "ok: snapshot $id matches its restore, read at offset $off"; fi
done
[ "$n" = 2 ] || bad "ids/ lists $n snapshots, want 2"

# The second snapshot is the only one with new.txt.
before=$fail
count() { ls -A "$1" 2>/dev/null | wc -l; }
series="$mnt/sources/files/h/data/src"
[ "$(count "$series")" = 3 ] || bad "sources/files/h/data/src lists $(count "$series") entries, want 2 times and latest"
[ -L "$series/latest" ] && [ -f "$series/latest/new.txt" ] ||
	bad "sources/files/h/data/src/latest is not a link to the newer snapshot"
[ "$(ls -A "$mnt" | tr '\n' ' ')" = "ids sources tags " ] || bad "mount root lists $(ls -A "$mnt"), want ids sources tags"
[ "$(count "$mnt/tags/t")" = 2 ] || bad "tags/t lists $(count "$mnt/tags/t") snapshots, want 2"
if [ "$fail" = "$before" ]; then echo "ok: sources, tags and latest"; fi

# A background job of a non-interactive shell starts with SIGINT ignored; the
# signal.NotifyContext in main re-enables it.
before=$fail
stop INT
[ "$code" = 0 ] || bad "ark mount exited $code after SIGINT, want 0"
if mountpoint -q "$mnt"; then bad "$mnt is still mounted after SIGINT"; fi
locks=$(ls -A "$repo/locks")
[ -z "$locks" ] || bad "locks left after unmount: $locks"
if [ "$fail" = "$before" ]; then echo "ok: SIGINT unmounts and leaves no lock"; fi

# A busy mount keeps serving after SIGINT; a second SIGINT quits anyway.
before=$fail
start
exec 3< "$series/latest/a.txt"
kill -INT "$pid"
sleep 1
kill -0 "$pid" 2>/dev/null || bad "busy mount exited after the first SIGINT"
stop INT
case $code in
0 | timeout) bad "busy mount after a second SIGINT: exit $code, want an error" ;;
esac
exec 3<&-
fusermount3 -u "$mnt" 2>/dev/null || true
locks=$(ls -A "$repo/locks")
[ -z "$locks" ] || bad "locks left after quitting a busy mount: $locks"
if [ "$fail" = "$before" ]; then echo "ok: a second SIGINT quits a busy mount"; fi

# A dropped ssh session sends SIGHUP: it unmounts like SIGINT.
before=$fail
start
stop HUP
[ "$code" = 0 ] || bad "ark mount exited $code after SIGHUP, want 0"
if mountpoint -q "$mnt"; then bad "$mnt is still mounted after SIGHUP"; fi
locks=$(ls -A "$repo/locks")
[ -z "$locks" ] || bad "locks left after SIGHUP: $locks"
if [ "$fail" = "$before" ]; then echo "ok: SIGHUP unmounts and leaves no lock"; fi

# The session sends SIGHUP twice, the kernel and the shell: a busy mount keeps
# serving through both and unmounts once it is free.
before=$fail
start
exec 3< "$series/latest/a.txt"
kill -HUP "$pid"
sleep 1
kill -HUP "$pid"
sleep 1
kill -0 "$pid" 2>/dev/null || bad "busy mount exited after a second SIGHUP"
exec 3<&-
stop HUP
[ "$code" = 0 ] || bad "ark mount exited $code after the mount was free, want 0"
if mountpoint -q "$mnt"; then bad "$mnt is still mounted after the second SIGHUP"; fi
locks=$(ls -A "$repo/locks")
[ -z "$locks" ] || bad "locks left after the second SIGHUP: $locks"
if [ "$fail" = "$before" ]; then echo "ok: a second SIGHUP does not quit a busy mount"; fi

# A mountpoint that is a regular file is refused before anything is mounted.
before=$fail
: > "$tmp/file"
set +e
"$ark" -r "$repo" mount "$tmp/file" > /dev/null 2>&1
code=$?
set -e
[ "$code" = 1 ] || bad "ark mount of a regular file exited $code, want 1"
if mountpoint -q "$tmp/file" || mount | grep -qF "$tmp/file"; then
	bad "a mount is left on the regular file"
	fusermount3 -u "$tmp/file" 2>/dev/null || true
fi
if [ "$fail" = "$before" ]; then echo "ok: a regular file is no mountpoint and nothing is mounted"; fi
[ "$fail" = 0 ]
