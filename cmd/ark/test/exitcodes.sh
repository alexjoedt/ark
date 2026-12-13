#!/usr/bin/env sh
# Drives the built binary against a temp local repository and checks the
# exit codes ark promises: 2 usage, 3 locked, 4 not found, 5 verify failed,
# 6 wrong password, 7 incomplete (backup and restore); SIGHUP and a closed output pipe exit 1 and release the
# lock.
# Each case runs twice, plain and with --json, where stdout must carry the
# error shape with the matching code; verify, check and repair index report
# exit 5 through their result object instead. Run from anywhere; needs go and
# python3.
set -eu

root=$(cd "$(dirname "$0")/../../.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

ark="$tmp/ark"
(cd "$root" && CGO_ENABLED=0 go build -o "$ark" ./cmd/ark)

export ARK_PASSWORD=exitcodes-password
printf 'wrong\n' > "$tmp/wrong"

repo="$tmp/repo"
src="$tmp/src"
mkdir -p "$src"
printf 'hello' > "$src/a.txt"
"$ark" -r "$repo" init > /dev/null
id=$("$ark" --json -r "$repo" backup "$src" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')

fail=0

# expect <code> <python check on the --json stdout as j> <args...>
expect() {
	want=$1; check=$2; shift 2
	set +e
	"$ark" "$@" > /dev/null 2>&1
	got=$?
	out=$("$ark" --json "$@" 2>/dev/null)
	gotj=$?
	set -e
	if [ "$got" != "$want" ] || [ "$gotj" != "$want" ]; then
		echo "FAIL: ark $*: exit $got, json exit $gotj, want $want" >&2
		fail=1
		return
	fi
	if ! printf '%s' "$out" | python3 -c "
import json, sys
j = json.load(sys.stdin)
assert $check, j
"; then
		echo "FAIL: ark --json $*: stdout does not satisfy $check: $out" >&2
		fail=1
		return
	fi
	echo "ok: ark $* -> $want"
}
usage="j['error']['code'] == 'usage' and j['error']['message']"
locked="j['error']['code'] == 'locked' and j['error']['message']"
not_found="j['error']['code'] == 'not_found' and j['error']['message']"
wrong_password="j['error']['code'] == 'wrong_password' and j['error']['message']"

expect 2 "$usage" snapshots
expect 2 "$usage" -r "local://$repo#frag" snapshots
expect 2 "$usage" -r "local://$repo?bogus=1;x" snapshots
expect 2 "$usage" -r "local://$repo?a=1&a=2" snapshots
expect 2 "$usage" -r "$repo" inspect
expect 2 "$usage" -r "$repo" restore --bogus "$id" "$tmp/out"
expect 2 "$usage" -r "$repo" snapshots "$id"
expect 2 "$usage" -r "$repo" forget --yes "$id" --source nosuch
expect 4 "$not_found" -r "$repo" inspect nope
expect 4 "$not_found" -r "$repo" verify nope
expect 4 "$not_found" -r "$repo" ls "$id" nosuch
expect 4 "$not_found" -r "$repo" restore --dry-run --path nosuch "$id" "$tmp/nosuch-out"
expect 4 "$not_found" -r "$repo" restore --path nosuch "$id" "$tmp/nosuch-out"
expect 6 "$wrong_password" --password-file "$tmp/wrong" -r "$repo" snapshots
expect 2 "$usage" --insecure-no-password -r "$repo" snapshots
expect 2 "$usage" -r "$repo" repair
expect 2 "$usage" -r "$repo" repair indx
expect 2 "$usage" -r "$repo" --concurrency 0 snapshots
expect 2 "$usage" -r "$repo" --concurrency -3 snapshots
expect 2 "$usage" -r "$repo" --lock-wait -1s snapshots
expect 2 "$usage" -r "$repo" docker backup --stop-timeout -5s v
expect 2 "$usage" -r "$tmp/new" init --chunk-min 0
expect 2 "$usage" -r "$repo" backup -t '' "$src"
expect 2 "$usage" -r "$repo" snapshots -t ''
expect 2 "$usage" -r "$repo" find -t '' a.txt
expect 2 "$usage" -r "$repo" forget -n -t '' --all
expect 2 "$usage" help nosuch
expect 2 "$usage" docker help nosuch
expect 2 "$usage" -r ftp://h/p snapshots
expect 2 "$usage" -r 'sftp://h/p?insecure=2' snapshots
expect 2 "$usage" -r 'sftp://h/p?identty=/k' snapshots

# a file the user may not read is left out with a warning: the snapshot is
# stored and the exit code is 7; root reads the file, so it has no such case
if [ "$(id -u)" != 0 ]; then
	mkdir "$tmp/src7"
	printf 'hello' > "$tmp/src7/a.txt"
	printf 'secret' > "$tmp/src7/locked.txt"
	chmod 000 "$tmp/src7/locked.txt"
	"$ark" -r "$tmp/repo7" init > /dev/null
	expect 7 "j['stats']['total_files'] == 1 and j['stats']['warnings'] == 1 and len(j['warnings']) == 1" \
		-r "$tmp/repo7" backup "$tmp/src7"
	# a backup that could read no entry below its root stores nothing and
	# exits 1, so retention never counts it against the snapshot before
	mkdir -p "$tmp/src1/locked"
	printf 'secret' > "$tmp/src1/locked/b.txt"
	chmod 000 "$tmp/src1/locked"
	expect 1 "j['error']['code'] == 'error' and 'nothing is stored' in j['error']['message']" \
		-r "$tmp/repo7" backup "$tmp/src1"
	chmod 700 "$tmp/src1/locked"
fi

# a restore that cannot set an xattr restores the file, warns and exits 7; so
# does one that skips a device node it may not make (not as root). The
# archive of the first snapshot gets the entry and goes into its own repository.
# rewrite <out.tar> <xattr|device>
rewrite() {
	"$ark" -r "$repo" export "$id" | python3 -c '
import sys, tarfile
src = tarfile.open(fileobj=sys.stdin.buffer, mode="r|")
dst = tarfile.open(sys.argv[1], "w", format=tarfile.PAX_FORMAT)
for m in src:
	if sys.argv[2] == "xattr" and m.name == "data/a.txt":
		m.pax_headers["SCHILY.xattr.system.ark-refused"] = "v"
	dst.addfile(m, src.extractfile(m) if m.isfile() else None)
if sys.argv[2] == "device":
	d = tarfile.TarInfo("data/null")
	d.type, d.mode, d.devmajor, d.devminor = tarfile.CHRTYPE, 0o666, 1, 3
	dst.addfile(d)
dst.close()
' "$1" "$2"
}
rewrite "$tmp/xattr.tar" xattr
"$ark" -r "$tmp/repo7r" init > /dev/null
"$ark" -q -r "$tmp/repo7r" import "$tmp/xattr.tar" > /dev/null
expect 7 "j['files_restored'] == 1 and len(j['warnings']) == 1 and j['skipped'] == []" \
	-r "$tmp/repo7r" restore "$id" "$tmp/restored7"
if [ "$(id -u)" != 0 ]; then
	rewrite "$tmp/device.tar" device
	"$ark" -r "$tmp/repo7d" init > /dev/null
	"$ark" -q -r "$tmp/repo7d" import "$tmp/device.tar" > /dev/null
	expect 7 "j['files_restored'] == 1 and len(j['skipped']) == 1 and j['warnings'] == []" \
		-r "$tmp/repo7d" restore "$id" "$tmp/restored7d"
fi

# an import stalled on an empty fifo holds a shared lock, prune needs the
# exclusive one; locks are sealed, so a live process has to hold it
mkfifo "$tmp/fifo"
"$ark" -q -r "$repo" import - < "$tmp/fifo" > /dev/null 2>&1 &
held=$!
exec 3> "$tmp/fifo"
for _ in $(seq 50); do
	if [ -n "$(ls "$repo/locks" 2>/dev/null)" ]; then break; fi
	sleep 0.1
done
sleep 0.5 # past the lock settle delay of the import
expect 3 "$locked" -r "$repo" prune --yes
exec 3>&-
wait "$held" || true

# a dropped ssh session (SIGHUP) cancels the run like ^C: exit 1, lock gone
"$ark" -q -r "$repo" import - < "$tmp/fifo" > /dev/null 2>&1 &
held=$!
exec 3> "$tmp/fifo"
locked_now=
for _ in $(seq 50); do
	if [ -n "$(ls "$repo/locks" 2>/dev/null)" ]; then
		locked_now=1
		break
	fi
	sleep 0.1
done
kill -HUP "$held"
set +e
wait "$held"
got=$?
set -e
exec 3>&-
if [ -z "$locked_now" ]; then
	echo "FAIL: import took no lock within 5 s, SIGHUP released nothing" >&2
	fail=1
elif [ "$got" != 1 ] || [ -n "$(ls "$repo/locks")" ]; then
	echo "FAIL: import after SIGHUP: exit $got, want 1, locks: $(ls "$repo/locks")" >&2
	fail=1
else
	echo "ok: SIGHUP -> 1, lock released"
fi

# a full device as stdout: the text of a listing is cut short, so exit 1 as
# the --json form does
if [ -w /dev/full ]; then
	set +e
	"$ark" -r "$repo" snapshots > /dev/full 2>/dev/null
	got=$?
	set -e
	if [ "$got" != 1 ]; then
		echo "FAIL: ark snapshots > /dev/full: exit $got, want 1" >&2
		fail=1
	else
		echo "ok: snapshots > /dev/full -> 1"
	fi
fi

# a reader that goes away (SIGPIPE): exit 1, nothing on stderr, lock gone;
# the archive is far larger than the pipe buffer, so the write hits it
head -c 4194304 /dev/urandom > "$src/big"
big=$("$ark" --json -r "$repo" backup "$src" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')
{
	set +e
	"$ark" -r "$repo" export "$big" 2> "$tmp/export.err"
	echo $? > "$tmp/export.code"
} | head -c 100 > /dev/null
got=$(cat "$tmp/export.code")
if [ "$got" != 1 ] || [ -s "$tmp/export.err" ] || [ -n "$(ls "$repo/locks")" ]; then
	echo "FAIL: export | head: exit $got, want 1, stderr: $(cat "$tmp/export.err")" >&2
	fail=1
else
	echo "ok: export | head -> 1, silent, lock released"
fi
"$ark" -q -r "$repo" forget --yes "$big"
rm "$src/big"
expect 0 "j['packs_deleted'] >= 0" -r "$repo" prune --yes

# a healthy repository repairs its index and exits 0; it indexes every stored
# pack, whatever the cases above left
packs=$(ls "$repo"/datapacks/*/* "$repo"/treepacks/*/* | wc -l)
expect 0 "j['packs_indexed'] == $packs and j['unreadable_packs'] == []" -r "$repo" repair index

# a data pack cut short fails verification: its chunks end before they should
for c in "$repo"/datapacks/*/*; do printf 'garbage' > "$c"; done
expect 5 "j['ok'] is False and j['corrupt_chunks']" -r "$repo" verify "$id"
expect 5 "j['errors'] and j['snapshots_checked'] == 1" -r "$repo" check
expect 5 "j['error']['code'] == 'verify_failed'" -r "$repo" restore "$id" "$tmp/restored"
datapacks=$(ls "$repo"/datapacks/*/* | wc -l)
expect 5 "j['packs_indexed'] == $packs and len(j['unreadable_packs']) == $datapacks" -r "$repo" repair index

exit $fail
