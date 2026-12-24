# Probe mode — running an isolated instance

A second `attention-controller` started with its own `-datadir` is **not**
isolated. `-datadir` redirects only the store; every other job the process
registers keeps running against the real machine.

Measured 2026-12-10, on a "scratch" instance:

```
event-ingest.go:254            … job=attention-watcher action=ingest files=10271
manager-wake-job.go:1649       … job=manager-wake action=wake items=1 manager=d0cbb89c-…
routine-gate-settle-job.go:232 … action=hold_routine_gate item=… rule=tier-operator
manager-gate-state.go:88       … path=~/.claude/state/attention/…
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

## `-probe-delivery-url` — the one arm a probe may register

`-probe-delivery-url` (env `PROBE_DELIVERY_URL`, default empty) registers the
**real** answer-delivery arm against that claude-wrapper URL instead of skipping
it. It is what lets the e2e suite exercise the product's own delivery path — the
`attentionWatcherJob` and `headlessAnswerDelivery` — with only the external
wrapper stubbed at the harness, rather than a probe-only settle shim.

The arm is registered with a no-op pane carrier (`probeNoopCarrier`, which
reports `DeliveryNoPane`) and a 200 ms tick (the fleet's is 2 s), so a held card
settles well inside the e2e specs' 1 s `Eventually`. The startup line then omits
`answer-delivery` from the skipped set — `probeModeSkipped(true)` — so the log
never names a running arm as skipped. Empty keeps the arm skipped and the probe
fully inert, exactly as before.

The probe's delivery arm reads its resume evidence hermetically too: the spawn
ledger is the probe's own datadir store (the e2e fixture seeds its ledger rows
through the running binary's `/api/1.0/session-ledger` endpoint, with a `cwd`),
and the transcript root is `<datadir>/transcripts`, never the host's
`~/.claude/projects`. A fixture that wants a resumable session must therefore
seed a `mode: headless` ledger row with an existing `cwd`; a row without one
keeps the refusal that names the missing record.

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

## The e2e harness runs the binary this way

`e2e/board_test.go` starts the real binary in `-probe-mode` (plus a hermetic
`-session-heartbeat-dir` and a `-probe-delivery-url` pointed at an in-process
stub wrapper), so `make e2e` cannot publish to prod, push prod metrics, run
kubectl against nuke-prod or write under `~/.claude`. Before that flag was
passed, a local e2e run was the incident above: every job the binary registers
ran against the operator's machine.

The stub wrapper (`wrapperStub`) records every answer/message request it
receives, so a spec can prove the product's own delivery arm carried the answer
rather than a probe-only shim writing `delivered` directly.

⚠️ The 60-65 red specs of 2026-12-04 were **not** this. They are a fixture
defect: the operator board renders only operator-targeted items
(`operatorTargetedItems`), and a card from an unowned session routes to the
fleet, so the fixture's cards never rendered and every row-waiting spec timed
out. The fixture now declares `OperatorOnly` (see `pushOfKind`).

A new outward job does not need to be added to the harness by hand — probe mode
returns before the non-probe registration, so it cannot run inside a test. The
two structural specs that keep that true are `probe_mode_wiring_test.go`'s
`registers exactly one job` (the in-process arms) and `registers exactly three
jobs through the maintenance path` (the always-on registrations that DO run in
probe mode). With `-probe-delivery-url` set the in-process count is **two**
(escalation + delivery), asserted by
`registers the delivery arm as a second job when -probe-delivery-url is set`.

## Killing it

The probe has no exit of its own:

```bash
pkill -f 'datadir=/tmp/ac-probe'
```
