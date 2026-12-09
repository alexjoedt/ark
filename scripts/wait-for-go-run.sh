#!/usr/bin/env bash
# wait-for-go-run.sh - Wait for a green Go workflow run on a commit
# Usage: ./scripts/wait-for-go-run.sh <sha>
#
# Polls the push runs of go.yml for the commit every 30 s for up to 20 min and exits 0
# at the first finished run whose jobs are all green (a re-run to green counts). It
# keeps waiting while no run is listed or runs are in progress without a green one,
# and fails naming the runs when every listed run has finished red, or on the timeout.
# INTERVAL and LIMIT (seconds) override the polling for a trial run.

set -Eeuo pipefail

sha=${1:-}
[ -n "$sha" ] || { echo "usage: $0 <sha>" >&2; exit 2; }
interval=${INTERVAL:-30}
limit=${LIMIT:-1200}

waited=0
while :; do
    runs=$(gh run list --commit "$sha" --workflow go.yml --event push --limit 50 \
        --json databaseId,status,conclusion,url)
    if [ "$(jq 'any(.[]; .status == "completed" and .conclusion == "success")' <<<"$runs")" = true ]; then
        echo "Go run is green for $sha"
        exit 0
    fi
    if [ "$(jq 'length > 0 and all(.[]; .status == "completed")' <<<"$runs")" = true ]; then
        echo "::error::no green Go run for $sha, finished red: $(jq -r '[.[] | "\(.url) (\(.conclusion))"] | join(", ")' <<<"$runs"); re-run the Go workflow, then this job"
        exit 1
    fi
    if [ "$waited" -ge "$limit" ]; then
        if [ "$(jq length <<<"$runs")" = 0 ]; then
            echo "::error::no Go run for $sha after $((limit / 60)) min"
        else
            echo "::error::no green Go run for $sha after $((limit / 60)) min, still running: $(jq -r '[.[] | "\(.url) (\(.status))"] | join(", ")' <<<"$runs")"
        fi
        exit 1
    fi
    echo "waiting for a green Go run on $sha ($(jq length <<<"$runs") listed)"
    sleep "$interval"
    waited=$((waited + interval))
done
