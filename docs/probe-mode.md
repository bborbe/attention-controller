# Probe mode — running an isolated instance

A second `attention-controller` started with its own `-datadir` is **not**
isolated. `-datadir` redirects only the store; every other job the process
registers keeps running against the real machine.

Measured 2026-12-10, on a "scratch" instance:

```
event-ingest.go:254            … job=attention-watcher action=ingest files=10271
manager-wake-job.go:1649       … job=manager-wake action=wake items=1 manager=d0cbb89c-…
routine-gate-settle-job.go:232 … action=hold_routine_gate item=… rule=tier-operator
manager-gate-state.go:88       … path=/Users/bborbe/.claude/state/attention/…
```

A probe meant to be side-effect free **woke a real manager and held real
gates**.

## The flag

```bash
attention-controller -probe-mode …
```

`-probe-mode` (env `PROBE_MODE`, default `false`) skips every job that reads
host state or acts on the host. What still runs: the store, the board, the
business API, the task index over `-vault-dir`, the answered sweep, and the
escalation job — which touches only this process's own store and installs the
vault-denial seam a probe needs to observe a denied read.

The process logs one `V(0)` line naming the arms it did not register:

```
job=attention-watcher action=probe_mode skipped=metrics-push,class-d-refusal,…,session-heartbeat-store
```

The list lives in `probeModeSkippedArms` (`probe_mode_wiring.go`) and is
asserted exactly by `probe_mode_wiring_test.go`, so an arm added to the binary
without being accounted for fails the suite.

## The command

```bash
mkdir -p /tmp/ac-probe /tmp/ac-probe-vault/'23 Topics' /tmp/ac-probe-vault/'24 Goals'
attention-controller \
  -listen=localhost:18099 \
  -jump-listen= \
  -attention-store-listen= \
  -datadir=/tmp/ac-probe \
  -vault-dir=/tmp/ac-probe-vault \
  -probe-mode \
  -v=2 > /tmp/ac-probe.log 2>&1 &
```

Leave every other path at its default. That is the point: the isolation must
hold **with the real `~/.claude` tree in place**, not because the paths were
redirected.

## Verifying it

Run for at least **60 s** at `-v=2` — 6 `ManagerWakeInterval` passes and 30
`EventIngestInterval` ticks — then:

```bash
grep -c 'action=probe_mode' /tmp/ac-probe.log                  # want 1
grep -c 'job=attention-watcher action=ingest' /tmp/ac-probe.log # want 0
grep -c 'job=manager-wake action=pass_elapsed' /tmp/ac-probe.log # want 0
grep -c 'action=hold_routine_gate\|action=settle_routine_gate' /tmp/ac-probe.log # want 0
```

`-v=2` and the window are load-bearing. `action=ingest` and
`action=pass_elapsed` are written **once per tick and once per pass whether or
not there is work**, so their absence over more than one interval is decisive.
`routine-gate-settle` writes nothing per tick — its absence proves nothing on
its own; `probe_mode_wiring_test.go` is what covers that arm.

## ⚠️ Never use a flagless run as the control

The obvious positive control — start the same binary *without* the flag and
watch the three line families appear — **is the incident re-run**. It wakes a
real manager and holds real gates. The control is the test:

```bash
go test -run TestSuite . -args -ginkgo.focus="probe mode"
```

which asserts probe mode registers exactly one job, and that the skipped list is
exactly the arms the binary ships.

## Killing it

The probe has no exit of its own:

```bash
pkill -f 'datadir=/tmp/ac-probe'
```
