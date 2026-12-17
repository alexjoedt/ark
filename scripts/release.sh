#!/usr/bin/env bash
# release.sh - Tag ark, arkdocker, arks3, arkrest and cmd/ark
# Usage: ./scripts/release.sh [--dry-run] [--push] <X.Y.Z | X.Y.Z-rc.N>
#
# Order: tag vX.Y.Z at the tip of main, bump arkdocker's require, tidy, commit, tag
# arkdocker/vX.Y.Z, the same for arks3, then arkrest at its own v0 version, then cmd/ark
# with all four requires. arkrest is tagged only when something under arkrest/ (go.mod and
# go.sum aside) differs from its last final tag, as arkrest/v0.(Y+1).0, the first one
# v0.1.0, with the -rc.N of a root rc (a higher N when that tag holds other code);
# otherwise cmd/ark requires the last tag. Each tidy resolves the previous tag from the
# remote, so a real run pushes each tag before the next step. main is
# protected (pull requests only), so the bump commits sit on a detached HEAD next to
# main and only the tags reach the remote; main's requires follow in a normal PR.
# Existing tags are skipped: after a failure, fix the cause and rerun the same command.

set -Eeuo pipefail

readonly ROOT_MOD=github.com/alexjoedt/ark
readonly DOCKER_MOD=$ROOT_MOD/arkdocker
readonly S3_MOD=$ROOT_MOD/arks3
readonly REST_MOD=$ROOT_MOD/arkrest
# Pathspec for "arkrest changed": its go.mod and go.sum follow every release.
readonly REST_CODE=(arkrest ':(exclude)arkrest/go.mod' ':(exclude)arkrest/go.sum')

usage() {
    echo "usage: $0 [--dry-run] [--push] <X.Y.Z | X.Y.Z-rc.N>" >&2
    exit 2
}

die() {
    echo "release: $*" >&2
    exit 1
}

dry_run=0
push=0
version=
for arg in "$@"; do
    case $arg in
        --dry-run) dry_run=1 ;;
        --push) push=1 ;;
        -*) usage ;;
        *) [[ -z $version ]] || usage; version=$arg ;;
    esac
done
[[ -n $version ]] || usage
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$ ]] ||
    die "version must be X.Y.Z or X.Y.Z-rc.N, got '$version'"
[[ $version =~ ^[01]\. ]] || die "major version must be 0 or 1, the module paths carry no /vN suffix"

cd "$(git rev-parse --show-toplevel)"

branch=$(git symbolic-ref --short -q HEAD || true)
[[ $branch == main ]] || die "must run on main, on '${branch:-detached HEAD}'"
[[ -z $(git status --porcelain --untracked-files=no) ]] || die "working tree is dirty"
if (( !dry_run && !push )); then
    die "a real run needs --push, each tidy resolves the previous tag from the remote; preview with --dry-run"
fi

# Fetch the tags just pushed straight from git, the proxy may not know them yet.
goprivate=$ROOT_MOD
if current=$(go env GOPRIVATE) && [[ -n $current ]]; then
    goprivate+=",$current"
fi

# arkrest keeps a version of its own. The tags hang off bump commits, not off main, so
# the tree is compared, not the ancestry.
rest_last=$(git tag --list 'arkrest/v0.*' | grep -E '^arkrest/v0\.[0-9]+\.[0-9]+$' | sort -V | tail -n 1 || true)
if [[ -z $rest_last ]]; then
    rest_next=0.1.0
elif ! git diff --quiet "$rest_last" HEAD -- "${REST_CODE[@]}"; then
    rest_minor=${rest_last#arkrest/v0.}
    rest_next=0.$(( ${rest_minor%%.*} + 1 )).0
fi
if [[ -z ${rest_next:-} ]]; then
    rest_tag=$rest_last
elif [[ $version == *-rc.* ]]; then
    # An rc of an abandoned root version may have left the same tag on older code.
    rest_rc=${version#*-rc.}
    rest_tag=arkrest/v$rest_next-rc.$rest_rc
    while git rev-parse -q --verify "refs/tags/$rest_tag" >/dev/null &&
        ! git diff --quiet "$rest_tag" HEAD -- "${REST_CODE[@]}"; do
        rest_rc=$(( rest_rc + 1 ))
        rest_tag=arkrest/v$rest_next-rc.$rest_rc
    done
else
    rest_tag=arkrest/v$rest_next
fi
rest_version=${rest_tag#arkrest/}

# The arkrest require in cmd/ark/go.mod on main may name a commit (the pin of a feature
# branch); one that is not on main, or that is behind arkrest/ on main, was never built
# from this tree. A stale pin means the re-pin after the squash merge is missing
# (docs/releasing.md). It stops a release only before the root tag exists: the re-pin moves
# main away from that tag, and the release writes its own require anyway.
rest_pin=$(awk -v m="$REST_MOD" '{ for (i = 1; i < NF; i++) if ($i == m) print $(i + 1) }' cmd/ark/go.mod)
if [[ $rest_pin =~ -[0-9]{14}-([0-9a-f]{12})$ ]]; then
    pin_commit=$(git rev-parse -q --verify "${BASH_REMATCH[1]}^{commit}" || true)
    stale=
    if [[ -z $pin_commit ]] || ! git merge-base --is-ancestor "$pin_commit" HEAD; then
        stale="cmd/ark requires arkrest $rest_pin, a commit that is not on main: re-pin it after the squash merge"
    elif ! git diff --quiet "$pin_commit" HEAD -- "${REST_CODE[@]}"; then
        stale="cmd/ark requires arkrest $rest_pin, which is behind arkrest/ on main: re-pin it"
    fi
    if [[ -n $stale ]]; then
        git rev-parse -q --verify "refs/tags/v$version" >/dev/null || die "$stale"
        echo "release: warning: $stale" >&2
    fi
fi

tags=("v$version" "arkdocker/v$version" "arks3/v$version" "$rest_tag" "cmd/ark/v$version")
resume="$0 $version"
if (( push )); then
    resume="$0 --push $version"
fi

on_error() {
    echo >&2
    echo "release: failed, see the last command above" >&2
    local remote= t
    if (( push )); then
        remote=$(git ls-remote --tags origin 2>/dev/null || true)
    fi
    for t in "${tags[@]}"; do
        local state=missing
        if git rev-parse -q --verify "refs/tags/$t" >/dev/null; then
            state=local
            [[ $remote == *"refs/tags/$t"* ]] && state="local, pushed"
        fi
        echo "  $t: $state" >&2
    done
    echo "discard uncommitted go.mod/go.sum changes (git checkout -- <files>), fix the cause, then resume:" >&2
    echo "  $resume" >&2
    git checkout -q main 2>/dev/null || true
}
trap on_error ERR

show() {
    local out= a
    for a in "$@"; do
        [[ $a =~ [[:space:]] ]] && a="'$a'"
        out+=" $a"
    done
    echo "+$out"
}

run() {
    show "$@"
    if (( !dry_run )); then
        "$@"
    fi
}

tag() {
    local name=$1 msg=$2
    if git rev-parse -q --verify "refs/tags/$name" >/dev/null; then
        echo "tag $name exists, skipping"
    else
        run git tag -a "$name" -m "$msg"
    fi
    if (( push )); then
        run git push origin "$name"
    fi
}

# bump <dir> <commit message> <module@version>...: require each module, tidy outside
# the workspace and commit when anything changed.
bump() {
    local dir=$1 msg=$2 m
    shift 2
    local req=()
    for m in "$@"; do
        req+=("-require=$m")
    done
    run go -C "$dir" mod edit "${req[@]}"
    run env GOWORK=off GOPRIVATE="$goprivate" go -C "$dir" mod tidy
    run git add -- "$dir/go.mod" "$dir/go.sum"
    if (( dry_run )) || ! git diff --cached --quiet; then
        run git commit -q -m "$msg"
    fi
}

tag "v$version" "ark v$version"

# The bump commits never land on main: tags keep them alive.
run git checkout -q --detach

bump arkdocker "chore(arkdocker): require ark v$version" "$ROOT_MOD@v$version"
tag "arkdocker/v$version" "arkdocker v$version"

bump arks3 "chore(arks3): require ark v$version" "$ROOT_MOD@v$version"
tag "arks3/v$version" "arks3 v$version"

if [[ $rest_tag != "$rest_last" ]]; then
    bump arkrest "chore(arkrest): require ark v$version" "$ROOT_MOD@v$version"
fi
# Also for the last tag: a run that failed to push it left it here only.
tag "$rest_tag" "arkrest $rest_version"

bump cmd/ark "chore(cmd/ark): require ark, arkdocker, arks3 $version and arkrest $rest_version" \
    "$ROOT_MOD@v$version" "$DOCKER_MOD@v$version" "$S3_MOD@v$version" "$REST_MOD@$rest_version"
tag "cmd/ark/v$version" "cmd/ark v$version"

run git checkout -q main

if (( dry_run )); then
    echo "dry run, nothing tagged, committed or pushed"
else
    echo "released $version: ${tags[*]}"
fi
