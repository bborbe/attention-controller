#!/usr/bin/env bash
# Copyright (c) 2026 Benjamin Borbe All rights reserved.
# Use of this source code is governed by a BSD-style
# license that can be found in the LICENSE file.
#
# metrics-scrape-window.sh — regression check for the /metrics cold-read stall.
#
# Samples GET /metrics N times at a fixed interval and decides from the window
# alone. It restarts nothing and reads no state, so it is safe from CI or cron.
#
# Exit codes:
#   0  the window is clean: max < PASS_S and the recompute counter advanced
#   1  a sample took >= SLOW_FAIL_S — the stall is present
#   2  inconclusive: no slow sample, but the window cannot prove a clean one
#      (max >= PASS_S, or the recompute counter is absent or did not advance)
#
# On a build without attention_stage_delta_recomputes_total the counter is
# absent, so a clean-looking window is still exit 2: absence of the counter is
# not evidence that a recompute happened.
#
# Every run prints the deployed binary's build identity first, because a peer
# redeploys this service and a window is only meaningful against the build it
# measured.

set -uo pipefail

METRICS_URL="${METRICS_URL:-http://127.0.0.1:18080/metrics}"
# BINARY defaults to whatever attention-controller is on PATH, so the script
# carries no machine-local path. Point it at another build with BINARY=...
BINARY="${BINARY:-$(command -v attention-controller || true)}"
SAMPLES="${SAMPLES:-20}"
INTERVAL_S="${INTERVAL_S:-20}"
SLOW_FAIL_S="${SLOW_FAIL_S:-5}"
PASS_S="${PASS_S:-2}"

# The counter is optional by design: the baseline build has none.
COUNTER_NAME="attention_stage_delta_recomputes_total"

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
body="$WORK/body"

echo "=== metrics scrape window ==="
echo "url:      $METRICS_URL"
echo "samples:  $SAMPLES every ${INTERVAL_S}s (~$((SAMPLES * INTERVAL_S))s)"
echo "binary:   ${BINARY:-<not found on PATH>}"
if [ -n "$BINARY" ]; then
	echo "identity: $(go version -m "$BINARY" 2>/dev/null | grep -m1 $'\tmod\t' || echo 'unavailable')"
else
	echo "identity: unavailable — set BINARY=<path> to name the build"
fi
echo "started:  $(date -u +%Y-%m-%dT%H:%M:%SZ)"
echo ""

max=0
slow=0
failures=0
counter_first=""
counter_last=""
counter_seen=0

for i in $(seq 1 "$SAMPLES"); do
	ts=$(date -u +%Y-%m-%dT%H:%M:%SZ)
	# -w writes the timing to stdout; the body goes to a temp file so the
	# counter can be read from it.
	out=$(curl -sS -o "$body" -w '%{http_code} %{time_total}' --max-time 120 "$METRICS_URL" 2>/dev/null)
	rc=$?
	if [ "$rc" -ne 0 ]; then
		code=000
		dur=0
	else
		read -r code dur <<<"$out"
	fi

	if [ "$code" != "200" ]; then
		failures=$((failures + 1))
		echo "$ts $code FAILED"
	else
		awk -v t="$ts" -v d="$dur" 'BEGIN{ if (d+0 >= 5) printf "%s %s SLOW\n", t, d; else printf "%s %s\n", t, d }'
	fi

	# Track max with awk so sub-second values compare correctly.
	max=$(awk -v a="$max" -v b="$dur" 'BEGIN{ print (b+0 > a+0) ? b : a }')

	if awk -v d="$dur" -v s="$SLOW_FAIL_S" 'BEGIN{ exit !(d+0 >= s+0) }'; then
		slow=$((slow + 1))
	fi

	# Read the recompute counter if this build exposes it. grep exits 1 on a
	# miss, which is expected on the baseline build and must not abort the
	# loop (hence `set -uo pipefail` above rather than `-e`).
	if value=$(grep -m1 "^${COUNTER_NAME} " "$body" 2>/dev/null | awk '{print $2}'); then
		if [ -n "$value" ]; then
			counter_seen=$((counter_seen + 1))
			[ -z "$counter_first" ] && counter_first="$value"
			counter_last="$value"
		fi
	fi

	if [ "$i" -lt "$SAMPLES" ]; then
		sleep "$INTERVAL_S"
	fi
done

echo ""
echo "=== verdict ==="
echo "finished:  $(date -u +%Y-%m-%dT%H:%M:%SZ)"
echo "max:       ${max}s"
echo "slow(>=${SLOW_FAIL_S}s): $slow"
echo "failed requests: $failures"
if [ "$counter_seen" -gt 0 ]; then
	echo "counter:   $COUNTER_NAME $counter_first -> $counter_last (seen in $counter_seen/$SAMPLES samples)"
else
	echo "counter:   $COUNTER_NAME ABSENT (build predates the fix)"
fi

if [ "$slow" -gt 0 ]; then
	echo "RESULT: FAIL — $slow sample(s) at or above ${SLOW_FAIL_S}s"
	exit 1
fi

if [ "$failures" -gt 0 ]; then
	echo "RESULT: INCONCLUSIVE — $failures request(s) failed; the window did not measure cleanly"
	exit 2
fi

if ! awk -v m="$max" -v p="$PASS_S" 'BEGIN{ exit !(m+0 < p+0) }'; then
	echo "RESULT: INCONCLUSIVE — max ${max}s is not below ${PASS_S}s and no sample hit ${SLOW_FAIL_S}s"
	exit 2
fi

if [ "$counter_seen" -eq 0 ]; then
	echo "RESULT: INCONCLUSIVE — no slow sample, but this build exposes no recompute counter, so a recompute inside the window cannot be shown"
	exit 2
fi

if awk -v a="$counter_first" -v b="$counter_last" 'BEGIN{ exit !(b+0 > a+0) }'; then
	echo "RESULT: PASS — max ${max}s < ${PASS_S}s and the recompute counter advanced"
	exit 0
fi

echo "RESULT: INCONCLUSIVE — max ${max}s is clean but the recompute counter did not advance inside the window"
exit 2
