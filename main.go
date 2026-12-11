// Copyright (c) 2025 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	libkv "github.com/bborbe/kv"
	"github.com/bborbe/log"
	libmetrics "github.com/bborbe/metrics"
	"github.com/bborbe/run"
	libsentry "github.com/bborbe/sentry"
	"github.com/bborbe/service"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	bolt "go.etcd.io/bbolt"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/attnlog"
	"github.com/bborbe/attention-controller/pkg/boardmetrics"
	"github.com/bborbe/attention-controller/pkg/buildidentity"
	"github.com/bborbe/attention-controller/pkg/factory"
	"github.com/bborbe/attention-controller/pkg/handler"
	"github.com/bborbe/attention-controller/pkg/windows"
)

func main() {
	app := &application{}
	os.Exit(runMain(context.Background(), app))
}

type application struct {
	// Optional, unlike the notification-controller precedent: Sentry is error
	// reporting for a deployed stage, and requiring it made a local run
	// impossible without a teamvault-resolved DSN. An empty DSN disables error
	// reporting rather than failing startup. This repo has no deployed stage
	// yet, so nothing here depends on the flag; a future deploy supplies
	// SENTRY_DSN from its own secret.
	SentryDSN   string `required:"false" arg:"sentry-dsn"                  env:"SENTRY_DSN"                  usage:"SentryDSN (empty disables error reporting)"                                                                                     display:"length"`
	SentryProxy string `required:"false" arg:"sentry-proxy"                env:"SENTRY_PROXY"                usage:"Sentry Proxy"`
	Listen      string `required:"true"  arg:"listen"                      env:"LISTEN"                      usage:"address to listen to"`
	DataDir     string `required:"true"  arg:"datadir"                     env:"DATADIR"                     usage:"data directory"`
	// ProbeMode skips every job that reads host state or acts on the host. See
	// probe_mode_wiring.go for why it is a flag and what it keeps running.
	ProbeMode       bool                 `required:"false" arg:"probe-mode"                  env:"PROBE_MODE"                  usage:"skip every job that reads host state or acts on the host; the store, board and vault reads still run — for an isolated probe"                    default:"false"`
	deniedWatch     pkg.VaultDeniedWatch // one per process; see initVaultDeniedWatch
	HeartbeatWindow string               `required:"false" arg:"heartbeat-window"            env:"HEARTBEAT_WINDOW"            usage:"how stale a heartbeat:<path> mtime may be before the producer counts as finished"                                                                default:"15m"`
	// SessionHeartbeatWindow is how stale a SESSION heartbeat may be before the
	// session counts as gone. ⚠️ It is deliberately NOT HeartbeatWindow, and
	// the two must not be collapsed onto one number: this one bounds how long a
	// killed session can still read Live (the board's `Stale Nm` card depends
	// on it), while HeartbeatWindow protects a cron job that runs every ten
	// minutes from being declared dead. One number cannot serve both.
	//
	// 60s against the 30s post interval is one whole missed tick of slack.
	SessionHeartbeatWindow string `required:"false" arg:"session-heartbeat-window"    env:"SESSION_HEARTBEAT_WINDOW"    usage:"how stale a session heartbeat may be before the session counts as gone"                                                                          default:"60s"`
	// SessionHeartbeatRetention is how long a heartbeat row is kept before the
	// store prunes it from the snapshot and the directory.
	//
	// ⚠️ It is deliberately NOT SessionHeartbeatWindow. The window bounds
	// liveness; retention bounds how long a POSTED row stays answerable. A row
	// past the window still answers `stale`, and session-liveness.py resolves
	// prefixes against it — pruning at the window would make a posted-and-stale
	// id read as never-posted (404), collapsing the one distinction the
	// endpoint exists to keep. Seven days keeps every row a resume could
	// plausibly reach while stopping the unbounded accumulation that made the
	// list 1,600 rows and 318 KB.
	SessionHeartbeatRetention string `required:"false" arg:"session-heartbeat-retention" env:"SESSION_HEARTBEAT_RETENTION" usage:"how long a posted session heartbeat row is kept before the store prunes it"                                                                      default:"168h"`
	// SessionHeartbeatDir is the heartbeat store directory. ⚠️ Empty resolves
	// to the EXISTING supervisor store (`~/.local/state/claude-supervisor/live`)
	// rather than to a new one — this endpoint extends that store, and the
	// supervisor scripts keep reading the same files.
	SessionHeartbeatDir string `required:"false" arg:"session-heartbeat-dir"       env:"SESSION_HEARTBEAT_DIR"       usage:"directory holding the session heartbeat store (empty resolves to the supervisor's existing store)"`
	AnsweredMaxAge      string `required:"false" arg:"answered-max-age"            env:"ANSWERED_MAX_AGE"            usage:"how old an answered item may be before the store closes it; must stay well above the slowest consumer's poll interval"                           default:"1h"`
	SessionsDir         string `required:"false" arg:"sessions-dir"                env:"SESSIONS_DIR"                usage:"directory holding the session registry used to resolve session:<id> liveness"`
	// SessionLiveness selects how producer liveness is resolved.
	//
	// ⚠️ `registry` (the default) is the host-local behaviour: the registry
	// directory is read. `off` wires a checker that reports every session live —
	// the cluster backend's mode, where the registry names sessions on one host
	// and every producer elsewhere reads as gone. Since 2026-11-15 a gone
	// producer prunes no stored item in either mode (`expires_at` is the one
	// clock); the verdict still decides duplicate suppression on push.
	//
	// ⚠️ An unrecognised value is a startup error, never a silent fallback:
	// guessing is the one answer that is wrong whichever way it guesses.
	SessionLiveness   string `required:"false" arg:"session-liveness"            env:"SESSION_LIVENESS"            usage:"how producer liveness is resolved: 'registry' reads the session registry; 'off' reports every session live (a cluster backend)"                  default:"registry"`
	AttentionStateDir string `required:"false" arg:"attention-state-dir"         env:"ATTENTION_STATE_DIR"         usage:"directory holding the producers' event logs the page resolves item provenance from"`

	// AttentionWrapperURL is the claude-wrapper the routine-gate settle arm
	// answers through. ⚠️ Empty leaves that arm unregistered rather than guessing
	// a host: a settle arm pointed at the wrong wrapper would answer gates in a
	// process this one does not own.
	AttentionWrapperURL string `required:"false" arg:"attention-wrapper-url" env:"ATTENTION_WRAPPER_URL" usage:"claude-wrapper base URL the routine-gate settle arm answers through (empty disables that arm)" default:"http://127.0.0.1:18090"`

	// RetiredWatchers names the claude-supervisor scripts the watcher reaper
	// stops. Empty disables the reaper (the default). List only scripts that NO
	// plugin version still arms or runs as a hook: killing a hook or an armed
	// watcher breaks live sessions (incident 2026-11-20).
	RetiredWatchers string `required:"false" arg:"retired-watchers" env:"RETIRED_WATCHERS" usage:"comma-separated claude-supervisor script names whose running copies the reaper stops (empty disables the reaper, the default; list only scripts no plugin version still arms or runs as a hook)"`

	// AttentionRoutineBashClassifier is the settle arm's Bash classifier; `off` or a missing path is the rollback.
	AttentionRoutineBashClassifier string `required:"false" arg:"attention-routine-bash-classifier" env:"ATTENTION_ROUTINE_BASH_CLASSIFIER" usage:"permission-tier.py the routine-gate settle arm rates Bash gates with ('off' disables the Bash rule; empty resolves to ~/.claude/plugins/marketplaces/claude-supervisor/scripts/permission-tier.py)"`

	// AttentionContextDir is the statusline context-state directory the crossing
	// job reads. It is a separate setting from AttentionStateDir for the same
	// reason UnforwardedStateDir is: the statusline owns those files and their
	// lifetime, and a bad value must fail this one job rather than blind the
	// page's provenance read.
	AttentionContextDir string `required:"false" arg:"attention-context-dir" env:"ATTENTION_CONTEXT_DIR" usage:"directory holding the statusline context-state JSON the crossing job reads (empty resolves to ~/.claude/state/context)"`

	// UnforwardedStateDir is the directory the unforwarded-closers job scans. It
	// is a SEPARATE setting from AttentionStateDir on purpose: the job is the
	// port of a launchd tick that carried its own `--state-dir`, and pointing
	// that tick at a bad path is exactly how its error path is probed. Sharing
	// the provenance setting would make that probe also blind the page's
	// provenance read, which is a different failure.
	UnforwardedStateDir string `required:"false" arg:"unforwarded-state-dir" env:"UNFORWARDED_STATE_DIR" usage:"directory the unforwarded-closers job scans for attention event logs (empty resolves to ~/.claude/state/attention)"`

	// VaultDir is the directory holding the vault whose task files record the
	// session each task belongs to. ⚠️ Deliberately without a `default:`, unlike
	// SessionsDir and AttentionStateDir: an unset vault is a legitimate state,
	// and defaulting it would point the board at a guessed path instead of
	// simply rendering no task names.
	VaultDir string `required:"false" arg:"vault-dir"              env:"VAULT_DIR"              usage:"directory holding the vault whose task files record the session each task belongs to (empty renders no task names)"`
	// JumpListen is the address of the legacy pane-addressed jump listener.
	//
	// ⚠️ It is NOT the fleet-jump server's origin any more — that server is
	// being retired by the fold, and this process now serves the route itself on
	// the port its callers already use. `claude-supervisor/scripts/jump-link.py`
	// emits `http://127.0.0.1:1337/jump?pane=<N>&t=<token>` into nine manager
	// surfaces, so the default keeps those links working with no change on their
	// side; that is what makes this a one-service fold rather than a cross-repo
	// migration.
	//
	// ⚠️ Empty disables the legacy listener entirely. That is the switch for the
	// day the last consumer is re-pointed, and it is a configuration change
	// rather than a code change on purpose.
	JumpListen string `required:"false" arg:"jump-listen"            env:"JUMP_LISTEN"            usage:"address of the legacy pane-addressed jump listener (empty disables it)"                                                     default:"127.0.0.1:1337"`
	// JumpTokenPath is the file holding the jump token the legacy pane-addressed
	// route requires.
	// Empty resolves to ~/.claude/secrets/jump-token, the same path
	// claude-supervisor's jump-link.py reads, so the two surfaces cannot drift
	// onto different tokens. ⚠️ A credential: never logged, never rendered.
	//
	// ⚠️ The field holds the token's *path*, not the token, so it is not itself
	// secret material. It carries display:"length" anyway: argument.Parse()
	// dumps the config at startup, the field name matches the secret-shaped
	// rule, and the tag costs nothing but a less useful startup line. Both the
	// local review funnel and the bot flagged the omission, and a tag that is
	// correct for a credential-adjacent field is the cheaper default.
	JumpTokenPath string `required:"false" arg:"jump-token-path"        env:"JUMP_TOKEN_PATH"        usage:"file holding the jump token the legacy pane-addressed jump route requires (empty resolves to ~/.claude/secrets/jump-token)"                                  display:"length"`
	// AttentionStoreListen is the address of the second, cluster-reachable
	// listener. It serves the business API only, and every request to it must
	// carry the bearer token in AttentionStoreToken.
	//
	// ⚠️ Empty disables the listener entirely, which is a supported
	// configuration rather than a degenerate one — the same switch jump-listen
	// has, and the store then serves exactly as it does today. It is logged
	// rather than silent, so a client that stops reaching the store is traceable
	// to the setting that disabled it instead of to a bug.
	AttentionStoreListen string `required:"false" arg:"attention-store-listen" env:"ATTENTION_STORE_LISTEN" usage:"address of the second listener serving the business API behind a bearer token (empty disables it)"`
	// AttentionStoreToken is the bearer token every request to the second
	// listener must present.
	//
	// ⚠️ A credential: never logged, never rendered. display:"length" makes
	// argument.Parse()'s startup dump print this field's length rather than its
	// value.
	// ⚠️ Empty disables the second listener entirely — the store never serves
	// the API unauthenticated on a non-loopback address. That is the
	// fail-closed default, not a degenerate configuration.
	AttentionStoreToken string `required:"false" arg:"attention-store-token"  env:"ATTENTION_STORE_TOKEN"  usage:"bearer token every request to the second listener must present (empty disables the listener)"                                                                display:"length"`
	// TTSURL is the tts server's base URL. Optional: with no value the
	// read-aloud route is not registered and the page renders no read-aloud
	// control, so a host without a tts server serves the same page minus one
	// control rather than one that always fails.
	TTSURL          string            `required:"false" arg:"tts-url"                env:"TTS_URL"                usage:"base URL of the tts server the board's read-aloud control forwards to (empty disables it)"                                  default:"http://127.0.0.1:12000"`
	BuildGitVersion string            `required:"false" arg:"build-git-version"      env:"BUILD_GIT_VERSION"      usage:"Build Git version"                                                                                                          default:"dev"`
	BuildGitCommit  string            `required:"false" arg:"build-git-commit"       env:"BUILD_GIT_COMMIT"       usage:"Build Git commit hash"                                                                                                      default:"none"`
	BuildDate       *libtime.DateTime `required:"false" arg:"build-date"             env:"BUILD_DATE"             usage:"Build timestamp (RFC3339)"`
}

// boltOpenLockTimeout bounds how long a fresh process waits for the BoltDB file
// lock before failing the open.
//
// ⚠️ bbolt's DefaultOptions carries `Timeout: 0`, which waits FOREVER for the
// lock and ignores ctx. When a second process holds the file — a probe opened
// against the datadir, or a predecessor that has not finished exiting — the new
// instance parks in bbolt's 50 ms `flock` retry loop: it logs `application
// started`, never binds the listener, never logs an error, and launchd restarts
// it into the same hang. Proven 2026-11-16 by a copy-based reproduction; the
// SIGQUIT goroutine dump showed `main.(*application).Run → boltkv.OpenDir →
// OpenFile → bbolt.Open → bbolt.flock → time.Sleep(50ms)`. A bounded timeout
// turns that silent, unbounded hang into a logged `open db failed` error that
// KeepAlive can retry, instead of a process that looks alive and serves nothing.
const boltOpenLockTimeout = 15 * time.Second

// boltOpenOptions returns the BoltDB open options that bound the lock wait.
func boltOpenOptions() libboltkv.ChangeOptions {
	return func(opts *bolt.Options) {
		opts.Timeout = boltOpenLockTimeout
	}
}

// Run binds the board listener FIRST and initializes behind a startup gate.
//
// ⚠️ The ordering is the point. The BoltDB open can wait its whole lock timeout
// and the task index's boot build walks the vault, so a process that bound its
// port only after both read as a dead port for the length of a launchd restart
// — indistinguishable from a crash. The listener now answers within its bind:
// `/` renders a starting page naming the pending step, every API route answers
// 503 `{"status":"starting","step":…}`, `/readiness` is 503 and `/healthz` 200
// until init finishes and the gate hands the listener to the real router.
//
// ⚠️ The two halves run under service.Run, which cancels both when either
// returns: a failed init step is logged by step name and exits the process
// non-zero rather than leaving it serving "starting" forever, and a listener
// that cannot serve takes init down with it, as before.
//
// ⚠️ The db is closed HERE, after service.Run returns, never inside init: the
// listener is a sibling of init, not a child, so a db closed by init's own
// defer would close under requests the listener is still draining. service.Run
// waits for both halves, and runBoardListener returns only once Shutdown has
// drained every in-flight request — or, past its timeout, closed the
// connections it could not drain. The close itself is bounded (closeDBBounded),
// so a transaction a stuck handler still holds cannot keep the process alive.
func (a *application) Run(ctx context.Context, sentryClient libsentry.Client) error {
	// The first line this process writes, before any step that can block, so a
	// hang is attributable from the stderr log rather than read as no start.
	glog.V(0).Infof(
		"starting attention-controller version=%s commit=%s listen=%s datadir=%s",
		a.BuildGitVersion, a.BuildGitCommit, a.Listen, a.DataDir,
	)
	libmetrics.NewBuildInfoMetrics().SetBuildInfo(a.BuildGitVersion, a.BuildGitCommit, a.BuildDate)

	// Rule R17: a channel's waiting window must outlast the route its card takes
	// to the last answerer. A violating definition fails the process at start —
	// a board that serves while its own windows drop answers is the defect this
	// check exists to make impossible, not one to discover from a lost reply.
	if err := windows.Default.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate windows")
	}

	// Bound synchronously, before any init step: a port that cannot be bound
	// fails the process at once rather than racing init.
	listener, err := net.Listen("tcp", a.Listen)
	if err != nil {
		return errors.Wrapf(ctx, err, "listen on %s failed", a.Listen)
	}
	gate := factory.CreateStartupGate(factory.CreateHealthzHandler(), promhttp.Handler())
	// Written by the init half, read only after service.Run has waited for it.
	var db libkv.DB
	runErr := service.Run(
		ctx,
		a.runBoardListener(listener, gate),
		a.initAndServe(sentryClient, gate, func(opened libkv.DB) { db = opened }),
	)
	if db != nil {
		closeDBBounded(db, dbCloseTimeout)
	}
	return runErr
}

// runBoardListener serves the board listener through the startup gate on the
// already-bound listener.
func (a *application) runBoardListener(listener net.Listener, gate http.Handler) run.Func {
	return func(ctx context.Context) error {
		glog.V(0).Infof(
			"starting http server listen on %s (starting screen until init completes)",
			listener.Addr(),
		)
		options := libhttp.CreateServerOptions()
		server := libhttp.CreateHTTPServer(a.Listen, gate, options)
		return serveUntilDone(ctx, server, listener, options.ShutdownTimeout)
	}
}

// serveUntilDone serves on listener until ctx ends, then shuts the server down.
//
// ⚠️ Unlike libhttp.NewServer, it returns only AFTER Shutdown has drained the
// in-flight requests (or hit its timeout and closed the rest) — the caller
// closes the db next, so returning at the start of Shutdown would close it under
// a running handler.
func serveUntilDone(
	ctx context.Context,
	server *http.Server,
	listener net.Listener,
	shutdownTimeout time.Duration,
) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	select {
	case err := <-serveErr:
		return errors.Wrap(ctx, err, "board listener failed")
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		// ⚠️ A drain that timed out leaves its handlers running on open
		// connections — Shutdown never cancels a request context — and the
		// caller closes the db next. Close drops every remaining connection,
		// which cancels each handler's request context, so nothing waits on a
		// client that will never hang up.
		glog.Warningf("board listener shutdown failed: %v; closing remaining connections", err)
		if err := server.Close(); err != nil {
			glog.Warningf("board listener close failed: %v", err)
		}
	}
	return nil
}

// dbCloseTimeout bounds how long Run waits for the db to close on shutdown.
const dbCloseTimeout = 1500 * time.Millisecond

// closeDBBounded closes db, giving up after timeout.
//
// ⚠️ bbolt's Close waits for every open transaction, and a handler the drain
// could not stop may still hold one. Waiting without a bound turned a stuck
// handler into a process that ignored SIGTERM until launchd killed it, so the
// wait is bounded: on timeout the process exits anyway and the OS releases the
// file lock. A committed transaction is already on disk, so nothing that was
// acknowledged is lost.
func closeDBBounded(db libkv.DB, timeout time.Duration) {
	closed := make(chan error, 1)
	go func() { closed <- db.Close() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-closed:
		if err != nil {
			glog.Warningf("close db failed: %v", err)
		}
	case <-timer.C:
		glog.Warningf("close db did not finish within %s; exiting without it", timeout)
	}
}

// beginStartJobs marks the last init step, which registers the runner's jobs.
// Unlike the other steps it is not wrapped in runInitStep: its end is the gate
// opening, logged by openGate.
func beginStartJobs(gate handler.StartupGate) {
	gate.Step("start-jobs")
	glog.V(0).Infof("init step=start-jobs action=start")
}

// openGate hands the board listener to the real router: the process is ready.
func (a *application) openGate(gate handler.StartupGate, router http.Handler) {
	gate.Open(router)
	glog.V(0).Infof("init step=start-jobs action=done; ready, serving board on %s", a.Listen)
}

// initAndServe runs the init steps behind the gate, then serves until ctx ends.
// onOpen receives the opened db; the caller owns closing it (see Run).
func (a *application) initAndServe(
	sentryClient libsentry.Client,
	gate handler.StartupGate,
	onOpen func(db libkv.DB),
) run.Func {
	return func(ctx context.Context) error {
		now := libtime.NewCurrentDateTime()
		var db libkv.DB
		err := runInitStep(ctx, gate, now, "open-db", func(ctx context.Context) error {
			opened, err := libboltkv.OpenDir(ctx, a.DataDir, boltOpenOptions())
			if err != nil {
				return errors.Wrap(ctx, err, "open db failed")
			}
			db = opened
			return nil
		})
		if err != nil {
			return err
		}
		onOpen(db)
		// A shutting-down process stops routing new requests to the real router;
		// the db itself is closed by Run once the listener has drained.
		defer gate.Close("shutting-down")

		// ⚠️ The task index is built BEFORE the store, not inside the server.
		// The store computes every item's `target` from the vault's goal/topic
		// pages, so it needs the same index the watcher rebuilds and the
		// provenance resolver reads — one index, one answer.
		var tasks pkg.TaskIndex
		err = runInitStep(ctx, gate, now, "build-task-index", func(ctx context.Context) error {
			tasks = pkg.NewTaskIndex(ctx, a.VaultDir, libtime.NewCurrentDateTime())
			return nil
		})
		if err != nil {
			return err
		}
		var deps storeDeps
		err = runInitStep(ctx, gate, now, "create-store", func(ctx context.Context) error {
			created, err := a.createStoreDeps(ctx, db, tasks)
			if err != nil {
				return err
			}
			deps = created
			return nil
		})
		if err != nil {
			return err
		}
		return a.createHTTPServer(sentryClient, db, deps, gate)(ctx)
	}
}

// storeDeps is what the store step builds and the server consumes.
type storeDeps struct {
	store           pkg.AttentionStore
	notifier        pkg.AttentionChangeNotifier
	boardMetrics    pkg.Metrics
	livenessChecker pkg.SessionLivenessChecker
	// boardToken is the per-process token the page carries; minted once so page
	// and verifier cannot disagree.
	boardToken string
	// childTokens binds a child's token to its session id; one instance so the
	// registration route and the verifier share it.
	childTokens *handler.ChildTokenRegistry
	// spawnerToken authorises a registration; empty disables the route.
	spawnerToken string
	tasks        pkg.TaskIndex
	// claims is the ONE live-invocation store this process hands to every
	// reader and writer of a claim: the claim routes, the board's row render and
	// the watcher's hold sweep. It shares the process's db handle, so it reads
	// the same bucket the attention store's own guard writes through.
	claims pkg.ClaimStore
}

// createStoreDeps builds the liveness checker, the board metrics and the store.
func (a *application) createStoreDeps(
	ctx context.Context,
	db libkv.DB,
	tasks pkg.TaskIndex,
) (storeDeps, error) {
	// ⚠️ One liveness checker, two consumers: the store prunes items whose
	// producer it reads as gone, and the provenance resolver counts the live
	// managers that cover a worker. Two checkers would be two caches that could
	// disagree about whether the same manager is alive.
	livenessChecker, err := a.sessionLivenessChecker(ctx)
	if err != nil {
		return storeDeps{}, err
	}
	// ⚠️ The Prometheus counter is in-process and starts at zero on every start,
	// so it is seeded from the durable total the store persists. Without this the
	// metric resets on every restart and goal SC3 — zero lost answers per week,
	// read as a counter — could never be evidenced.
	initialLostAnswersTotal, err := pkg.LoadLostAnswersTotal(ctx, db)
	if err != nil {
		return storeDeps{}, errors.Wrap(ctx, err, "load lost answers total failed")
	}
	// Built once per process and injected, so every counter is registered on the
	// default registry — the one /metrics serves — exactly once. A second
	// registration of the same collector panics. It is built BEFORE the store so
	// the store can count a lost answer on its close transition.
	boardMetrics := boardmetrics.NewMetrics(
		prometheus.DefaultRegisterer,
		initialLostAnswersTotal,
	)

	// ⚠️ The ONE session-ledger store for this process, built here so both the
	// attention store (whose evidence sweep reads a session's pane) and the
	// /api/1.0/session-ledger endpoints share it. A second
	// NewSessionLedgerStore over the same db is a second handle on the same
	// BoltDB file, which BoltDB refuses with a lock timeout rather than a
	// readable error.
	sessionLedger := pkg.NewSessionLedgerStore(db)

	rawStore, err := a.createAttentionStore(
		ctx, db, livenessChecker, boardMetrics, sessionLedger, tasks,
	)
	if err != nil {
		return storeDeps{}, err
	}

	// One notifier, passed both ways: wrapped into the store so a successful
	// write signals it, and into the server so the board's live channel can
	// subscribe to it. Two instances would be a channel nothing writes to.
	notifier := pkg.NewAttentionChangeNotifier()

	// The notifier sits inside the store so a successful write signals it, and
	// the board's live channel subscribes to the same instance.
	store := pkg.NewNotifyingAttentionStore(rawStore, notifier)
	// The drain emits too: without this the emission log records only the typed
	// half of delivery, and 83% of deferred cards are delivered by the drain.
	// ⚠️ It builds its own sink rather than sharing the wake job's: both append to
	// ManagerWakeEmissionLogPath, and threading one value through createStoreDeps
	// and its two callers would add three parameters for no behavioural gain.
	store = pkg.NewEmittingAttentionStore(
		store, pkg.NewManagerWakeEmissionLog(), libtime.NewCurrentDateTime(),
	)

	// A sustained vault-read denial exits the process so launchd's successor is
	// evaluated against the grant afresh; three exits inside ten minutes stop the
	// loop and post one card naming the unreadable path.
	a.initVaultDeniedWatch(ctx, store)

	// The stage-delta histogram is registered on the same default registry, and
	// takes the process context so a cancelled process stops its reads.
	stageDelta := boardmetrics.NewStageDeltaCollector(
		ctx,
		prometheus.DefaultRegisterer,
		store,
		libtime.NewCurrentDateTime(),
	)
	// The fold runs on its own loop, never inside a scrape. main is the one
	// place a goroutine is permitted (go-concurrency/no-raw-go-func).
	stageDeltaRunner, ok := stageDelta.(interface{ Run() })
	if !ok {
		return storeDeps{}, errors.New(ctx, "stage-delta collector does not expose Run")
	}
	go stageDeltaRunner.Run()
	boardToken, err := handler.MintBoardToken()
	if err != nil {
		return storeDeps{}, errors.Wrap(ctx, err, "mint board token failed")
	}
	return storeDeps{
		boardToken:      boardToken,
		childTokens:     handler.NewChildTokenRegistry(),
		spawnerToken:    os.Getenv("ATTENTION_SPAWNER_TOKEN"),
		store:           store,
		notifier:        notifier,
		boardMetrics:    boardMetrics,
		livenessChecker: livenessChecker,
		// ⚠️ The notifier is wired in: a claim changes what the board serves for
		// the row, and the hook claims after the card's push has already woken the
		// stream. Without it an open board keeps saying "answer in the pane" for a
		// prompt that has just become answerable.
		claims: pkg.NewClaimStore(
			db,
			libtime.NewCurrentDateTime(),
			pkg.WithClaimNotifier(notifier),
		),
		// ⚠️ Carried into the deps, not only into the store. The task-index
		// watcher reads deps.tasks (main.go:1071) and panics on the first vault
		// write when it is the zero value — the store got the index, the struct
		// did not.
		tasks: tasks,
	}, nil
}

// createAttentionStore builds the attention store.
//
// ⚠️ Two values here resolve recorded schema silences rather than reading them
// from the schema: the heartbeat window (the schema requires the check but
// declares no field carrying it) and the session registry the session model is
// resolved against (the schema names no source). Both are documented on
// [[Attention Item Schema]] § Silences found while implementing, and both are
// injectable so a later step can replace them without touching the store.
func (a *application) createAttentionStore(
	ctx context.Context,
	db libkv.DB,
	livenessChecker pkg.SessionLivenessChecker,
	lostAnswers pkg.LostAnswerCounter,
	sessionLedger pkg.SessionLedgerStore,
	tasks pkg.TaskIndex,
) (pkg.AttentionStore, error) {
	heartbeatWindow, err := libtime.ParseDuration(ctx, a.HeartbeatWindow)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "parse heartbeat window '%s' failed", a.HeartbeatWindow)
	}
	options := []pkg.AttentionStoreOption{pkg.WithLostAnswers(lostAnswers)}
	// ⚠️ The expiry closer writes into the same event log the producers write,
	// so a fold replaying that log stops reporting a pruned item open. It is
	// attached only when a state dir resolves: with none, the store keeps its
	// pre-fix behaviour (delete the row, write no event) rather than failing
	// every prune on an empty path.
	stateDir := a.AttentionStateDir
	if stateDir == "" {
		resolved, resolveErr := defaultAttentionStateDir(ctx)
		if resolveErr != nil {
			glog.Warningf("resolve attention state dir failed: %v", resolveErr)
		}
		stateDir = resolved
	}
	if stateDir != "" {
		options = append(
			options,
			pkg.WithExpiryCloseWriter(attnlog.NewExpiryCloseWriter(stateDir)),
		)
	}
	// ⚠️ The pane lister and the session-ledger lookup are what let the evidence
	// sweep tell a DEAD target from an UNPROVABLE one. Without both, `targetGone`
	// answers false forever and the retirement never fires in this process — the
	// change would ship as a no-op while its tests passed. A host with no
	// WezTerm (a cluster backend) simply gets a lister whose listing fails, which
	// is unprovable, which reopens exactly as before.
	options = append(
		options,
		pkg.WithSessionPaneLookup(pkg.NewLedgerSessionPaneLookup(sessionLedger)),
		pkg.WithPaneLister(pkg.NewWeztermPaneLister(libtime.NewCurrentDateTime())),
	)
	// ⚠️ The Decision Record writer is attached only when a vault is configured.
	// See decisionRecordStoreOptions.
	options = append(options, decisionRecordStoreOptions(a.VaultDir)...)
	// ⚠️ The target resolver is what makes `target` a controller field rather
	// than a producer one. It reads the SAME task index the watcher rebuilds and
	// the wake job scopes with, so a card's target and the manager the wake job
	// decides owns it cannot disagree. A vault-less host still gets the seam:
	// NewGoalScope fails open on an empty dir, and an unresolvable owner targets
	// the operator.
	options = append(options, ownerTierStoreOption(sessionLedger, a.VaultDir, tasks))
	options = append(options, permissionTierStoreOption(a.AttentionRoutineBashClassifier))
	return pkg.NewAttentionStore(
		db,
		pkg.NewItemIDGenerator(),
		livenessChecker,
		libtime.NewCurrentDateTime(),
		*heartbeatWindow,
		options...,
	), nil
}

// createSessionHeartbeatStore builds the session-heartbeat store and resolves
// its window and retention.
//
// ⚠️ The window is this store's OWN named setting and is deliberately not
// HeartbeatWindow. The two bound different things: this one bounds how long a
// killed session can still read Live, while HeartbeatWindow stops a cron job
// that runs every ten minutes from being declared dead. One number cannot serve
// both — see the config field.
//
// ⚠️ It returns the SERVICE, not the handler-facing store: `main` hands the same
// instance to the router (Post/Get/List) and to the runner (Run). Two instances
// would be two snapshots that could disagree about the same session.
func (a *application) createSessionHeartbeatStore(
	ctx context.Context,
) (pkg.SessionHeartbeatService, libtime.Duration, error) {
	window, err := parseSessionHeartbeatWindow(ctx, a.SessionHeartbeatWindow)
	if err != nil {
		return nil, libtime.Duration(0), err
	}
	retention, err := parseSessionHeartbeatRetention(ctx, a.SessionHeartbeatRetention)
	if err != nil {
		return nil, libtime.Duration(0), err
	}
	now := libtime.NewCurrentDateTime()
	if a.SessionHeartbeatDir != "" {
		return pkg.NewSessionHeartbeatStore(a.SessionHeartbeatDir, now, *retention), window, nil
	}
	store, err := pkg.NewSessionHeartbeatStoreFromEnv(ctx, now, *retention)
	if err != nil {
		return nil, libtime.Duration(0), err
	}
	return store, window, nil
}

// parseSessionHeartbeatWindow resolves the session-heartbeat staleness window
// and refuses a non-positive one.
//
// ⚠️ **A zero or negative window is a startup error, not a value to accept.**
// `libtime.ParseDuration` rejects unparseable input but accepts `0s` and `-5m`
// happily, and `IsFresh` compares `age <= window` — so either value reports
// EVERY row dead at once, which is a board showing every live session as
// finished. That is the same collapse the sibling `parseAnsweredMaxAge` refuses
// for its own flag, and the two duration flags in this file must hold the same
// line rather than one guarding and the other not.
//
// It is a function rather than inline statements, for the sibling's reason: the
// branch that rejects a non-positive bound is the highest-consequence line
// here, and a spec can reach it directly instead of standing up the whole HTTP
// path.
func parseSessionHeartbeatWindow(ctx context.Context, raw string) (libtime.Duration, error) {
	window, err := libtime.ParseDuration(ctx, raw)
	if err != nil {
		return 0, errors.Wrapf(ctx, err, "parse session heartbeat window '%s' failed", raw)
	}
	if *window <= 0 {
		return 0, errors.Errorf(
			ctx, "session heartbeat window must be positive, got '%s'", raw,
		)
	}
	return *window, nil
}

// parseSessionHeartbeatRetention resolves the session-heartbeat retention bound
// and refuses a non-positive one.
//
// ⚠️ **A zero or negative retention is a startup error, not a value to accept.**
// The prune compares `at` against `now - retention`, so either value makes every
// row expired on the first reconcile — deleting the whole store at startup,
// including rows a reader still needs. Same rule, same reason as the sibling
// window parser.
func parseSessionHeartbeatRetention(
	ctx context.Context,
	raw string,
) (*libtime.Duration, error) {
	retention, err := libtime.ParseDuration(ctx, raw)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "parse session heartbeat retention '%s' failed", raw)
	}
	if *retention <= 0 {
		return nil, errors.Errorf(
			ctx, "session heartbeat retention must be positive, got '%s'", raw,
		)
	}
	return retention, nil
}

// registerSessionHeartbeatRoutes wires the session-heartbeat endpoints under
// /api/1.0/.
//
// ⚠️ The read is TWO routes and they answer different questions: the bare path
// lists every row (each carrying its own `live` flag, so a caller can count the
// live ones AND still see a session that recently died), while the
// /{sessionID} path answers one session and returns 404 for a row that does not
// exist. A caller that reads the 404 as `stale` collapses `absent` onto `stale`
// and renders a never-seen id the same as a killed session.
func registerSessionHeartbeatRoutes(
	router *mux.Router,
	store pkg.SessionHeartbeatStore,
	window libtime.Duration,
) {
	now := libtime.NewCurrentDateTime()
	router.Path("/api/1.0/session-heartbeat").
		Methods(http.MethodPost).
		Handler(factory.CreateSessionHeartbeatPostHandler(store))
	router.Path("/api/1.0/session-heartbeat").
		Methods(http.MethodGet).
		Handler(factory.CreateSessionHeartbeatListHandler(store, now, window))
	router.Path("/api/1.0/session-heartbeat/{sessionID}").
		Methods(http.MethodGet).
		Handler(factory.CreateSessionHeartbeatGetHandler(store, now, window))
}

// registerSessionRecordRoutes wires the session-record endpoints under
// /api/1.0/.
//
// ⚠️ **The stream is registered BEFORE the /{sessionID} read, and the order is
// load-bearing.** Gorilla mux matches in registration order and both patterns are
// one segment wide, so a /{sessionID} route registered first would capture
// `stream` as a session id and the change feed would answer 404 forever.
//
// ⚠️ The two reads answer different questions, exactly as the heartbeat's do: the
// bare path lists every record (each with `age_seconds` and `live`), while
// /{sessionID} answers one and returns 404 for an id never written. Collapsing
// `absent` onto `stale` is the distinction the read endpoints exist to keep.
func registerSessionRecordRoutes(
	router *mux.Router,
	store pkg.SessionRecordStore,
	notifier pkg.AttentionChangeNotifier,
	projector pkg.SessionRecordProjector,
	tokens *handler.ChildTokenRegistry,
) {
	router.Path("/api/1.0/session-record").
		Methods(http.MethodGet).
		Handler(factory.CreateSessionRecordListHandler(store, projector))
	router.Path("/api/1.0/session-record/stream").
		Methods(http.MethodGet).
		Handler(factory.CreateSessionRecordStreamHandler(store, notifier))
	router.Path("/api/1.0/session-record/{sessionID}").
		Methods(http.MethodGet).
		Handler(factory.CreateSessionRecordGetHandler(store, projector))
	router.Path("/api/1.0/session-record/{sessionID}/observed").
		Methods(http.MethodPost).
		Handler(factory.CreateSessionRecordPostHandler(store, tokens))
}

// registerSessionLedgerRoutes wires the spawn-ledger endpoints under
// /api/1.0/.
//
// ⚠️ **It shares the heartbeat's two-route shape, and for the same reason.** The
// bare path lists every row while the /{sessionID} path answers one and returns
// 404 for a row that does not exist — a caller that read the 404 as "not live"
// would collapse `never spawned` onto `ended`, which is the distinction a
// manager deciding whether to resume a worker has to make.
//
// ⚠️ **The third route, PATCH, is what makes the ledger writable by a server that
// did not spawn the row.** The worker a manager stops is often the one it did NOT
// spawn, and until PATCH existed that stop had nowhere to land: POST replaces a
// whole row, so an adopting server's write would have blanked the owner's fields,
// and the supervisor's single-writer guard refused it rather than lose them.
//
// ⚠️ The two stores are deliberately SEPARATE endpoints rather than one joined
// read. Identity comes from the ledger and liveness from the heartbeat, and a
// service that joined them here would be inventing a third answer neither store
// owns — the split `registry-rehydrate.mjs` keeps on the Node side.
func registerSessionLedgerRoutes(router *mux.Router, store pkg.SessionLedgerStore) {
	router.Path("/api/1.0/session-ledger").
		Methods(http.MethodPost).
		Handler(factory.CreateSessionLedgerPostHandler(store))
	router.Path("/api/1.0/session-ledger").
		Methods(http.MethodGet).
		Handler(factory.CreateSessionLedgerListHandler(store))
	router.Path("/api/1.0/session-ledger/{sessionID}").
		Methods(http.MethodGet).
		Handler(factory.CreateSessionLedgerGetHandler(store))
	// ⚠️ PATCH is the one write that is NOT a whole row, and it is what lets a
	// supervisor that adopted a row record a field on it. POST stays a full
	// replace: its callers hold the whole spawn record, and relaxing it would make
	// every existing writer's payload ambiguous.
	router.Path("/api/1.0/session-ledger/{sessionID}").
		Methods(http.MethodPatch).
		Handler(factory.CreateSessionLedgerPatchHandler(store))
}

// sessionLivenessChecker resolves the checker the store prunes through.
//
// ⚠️ `off` changes ONLY the store's checker. The page's provenance join reads
// the same registry through its own resolver and must keep working on a host,
// so the sessions-dir lookup is not short-circuited for the process — a cluster
// backend simply never consults it for liveness.
func (a *application) sessionLivenessChecker(
	ctx context.Context,
) (pkg.SessionLivenessChecker, error) {
	switch a.SessionLiveness {
	case "off":
		return pkg.NewAlwaysLiveSessionLivenessChecker(), nil
	case "", "registry":
		sessionsDir := a.SessionsDir
		if sessionsDir == "" {
			resolved, err := defaultSessionsDir(ctx)
			if err != nil {
				return nil, err
			}
			sessionsDir = resolved
		}
		return pkg.NewSessionLivenessChecker(sessionsDir), nil
	default:
		return nil, errors.Errorf(
			ctx,
			"unknown session-liveness '%s': expected 'registry' or 'off'",
			a.SessionLiveness,
		)
	}
}

// defaultSessionsDir resolves ~/.claude/sessions.
func defaultSessionsDir(ctx context.Context) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.Wrap(ctx, err, "resolve home dir failed")
	}
	return filepath.Join(home, ".claude", "sessions"), nil
}

// createProvenanceResolver builds the resolver the page joins item provenance
// from.
//
// ⚠️ All three directories are optional and an unresolved one is not fatal. A
// store running for k8s agents, cron jobs or dark-factory runs has neither a
// Claude Code state directory nor WezTerm, and it must still serve every item:
// the resolver reads nothing, every row renders with no provenance line, and
// the page is exactly what it was before this change. That degradation is the
// honest scoping of the page's standalone claim — it still works without Claude
// Code, but it works with provenance absent rather than without looking.
//
// The vault is the same story: no vault configured means no task name resolved,
// not a startup failure.
func (a *application) createProvenanceResolver(
	ctx context.Context,
	panes pkg.PaneLister,
	tasks pkg.TaskIndex,
	sessionLedger pkg.SessionLedgerStore,
	liveness pkg.SessionLivenessChecker,
) pkg.ProvenanceResolver {
	stateDir := a.AttentionStateDir
	if stateDir == "" {
		resolved, err := defaultAttentionStateDir(ctx)
		if err != nil {
			// Not fatal: an unresolvable home directory means no provenance
			// source, which is the same state as a host that has none.
			glog.Warningf("resolve attention state dir failed: %v", err)
		}
		stateDir = resolved
	}
	sessionsDir := a.SessionsDir
	if sessionsDir == "" {
		resolved, err := defaultSessionsDir(ctx)
		if err != nil {
			glog.Warningf("resolve sessions dir failed: %v", err)
		}
		sessionsDir = resolved
	}
	// ⚠️ The session ledger is the store the /api/1.0/session-ledger endpoint
	// serves, NOT the supervisor's retired file-backed directory under
	// ~/.local/state/claude-supervisor/sessions. That directory took its last
	// spawn on 2026-10-14T21:40:28Z; reading it leaves Headless false for every
	// worker spawned since, which withholds the board's Allow / Deny pair from
	// every recent headless park. The caller constructs the store once so this
	// resolver and the endpoint share ONE handle on ONE bucket.
	//
	// ⚠️ The task index is built once in createHTTPServer and passed in here — it
	// is never built per page, and never a second time for the watcher. The vault
	// holds thousands of task files, and the page is served continuously by the
	// SSE stream, so the whole vault must not be re-read on every render. The
	// resolver and the watcher share ONE index, because two indexes would be two
	// independent maps that could disagree about the same session.
	// ⚠️ The SAME checker the store prunes with, so a session the store reads
	// as live is the session coverage counts as a live manager — two checkers
	// would be two answers to "is this manager alive".
	return pkg.NewProvenanceResolverWithCoverage(
		pkg.NewEventLogReader(stateDir),
		sessionsDir,
		sessionLedger,
		panes,
		tasks,
		pkg.NewWorkerCoverage(tasks, liveness),
		libtime.NewCurrentDateTime(),
	)
}

// createWhoNeedsMeReader builds the reader behind GET /api/1.0/who-needs-me.
//
// It reuses the process's own store, provenance resolver and pane lister, and
// resolves the same state/sessions/transcripts directories the provenance
// resolver uses, so the feed and the board cannot disagree about the host.
func (a *application) createWhoNeedsMeReader(
	ctx context.Context,
	store pkg.AttentionStore,
	provenance pkg.ProvenanceResolver,
	panes pkg.PaneLister,
) pkg.WhoNeedsMeReader {
	stateDir := a.AttentionStateDir
	if stateDir == "" {
		resolved, err := defaultAttentionStateDir(ctx)
		if err != nil {
			glog.Warningf("who-needs-me: resolve attention state dir failed: %v", err)
		}
		stateDir = resolved
	}
	sessionsDir := a.SessionsDir
	if sessionsDir == "" {
		resolved, err := defaultSessionsDir(ctx)
		if err != nil {
			glog.Warningf("who-needs-me: resolve sessions dir failed: %v", err)
		}
		sessionsDir = resolved
	}
	transcriptsRoot, err := defaultTranscriptRoot(ctx)
	if err != nil {
		glog.Warningf("who-needs-me: resolve transcript root failed: %v", err)
	}
	return pkg.NewWhoNeedsMeReader(
		store,
		provenance,
		panes,
		pkg.NewTranscriptReader(transcriptsRoot),
		sessionsDir,
		stateDir,
		libtime.NewCurrentDateTime(),
	)
}

// registerWhoNeedsMeRoute wires GET /api/1.0/who-needs-me on the board router.
//
// ⚠️ Board-only, never inside registerAttentionAPIRoutes: that function is
// shared with the cluster-reachable listener, which has no WezTerm, registry or
// vault to join against, so the route would answer every field absent there.
func (a *application) registerWhoNeedsMeRoute(
	ctx context.Context,
	router *mux.Router,
	store pkg.AttentionStore,
	provenance pkg.ProvenanceResolver,
	panes pkg.PaneLister,
) {
	router.Path("/api/1.0/who-needs-me").
		Methods(http.MethodGet).
		Handler(factory.CreateWhoNeedsMeHandler(
			a.createWhoNeedsMeReader(ctx, store, provenance, panes),
		))
	// Both routes are board-only for the same reason: the board instance is the
	// one that types into a pane, so it is the one that queues a wake.
	a.registerPendingWakesRoute(router, store)
}

// defaultAttentionStateDir resolves ~/.claude/state/attention, the directory
// holding each producer's event log.
func defaultAttentionStateDir(ctx context.Context) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.Wrap(ctx, err, "resolve home dir failed")
	}
	return filepath.Join(home, ".claude", "state", "attention"), nil
}

// addUnforwardedClosersJob registers the in-process port of the
// `attention-unforwarded-closers` launchd tick.
//
// ⚠️ It scans once at startup and then every 900 s — the interval the plist
// carried — so the first cycle's line is present right after a restart and a
// bad state dir is visible without waiting a full interval.
//
// ⚠️ It is non-fatal when its paths cannot be resolved: the check is a
// diagnostic over other processes' state, and taking the board down over a
// missing home directory would cost the operator the surface the diagnostic
// exists to protect.
func (a *application) addUnforwardedClosersJob(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	liveness pkg.SessionLivenessChecker,
) {
	stateDir := a.UnforwardedStateDir
	if stateDir == "" {
		resolved, err := defaultAttentionStateDir(ctx)
		if err != nil {
			glog.Warningf("unforwarded-closers disabled: resolve state dir failed: %v", err)
			return
		}
		stateDir = resolved
	}
	home, err := os.UserHomeDir()
	if err != nil {
		glog.Warningf("unforwarded-closers disabled: resolve home dir failed: %v", err)
		return
	}
	scanner := pkg.NewUnforwardedClosersScanner(pkg.UnforwardedClosersConfig{
		StateDir:       stateDir,
		Store:          store,
		TranscriptRoot: filepath.Join(home, ".claude", "projects"),
		Now:            libtime.NewCurrentDateTime(),
	})
	// ⚠️ glog.Infof at V(0), not V(2): the cycle line is the operator-visible
	// measurement this job exists to produce, and it is read from the launchd
	// stderr log at default verbosity. A V-gated line would be invisible exactly
	// when the count matters.
	//
	// ⚠️ The liveness checker is the SAME instance the store resolves producer
	// liveness through, so "the session is live" has one answer in this process.
	// A second checker would let the arm card a session the store already reads
	// as gone.
	runner.Add(
		ctx,
		pkg.NewUnforwardedClosersJob(
			scanner,
			store,
			liveness,
			pkg.UnforwardedClosersInterval,
			glog.Infof,
		).Run,
	)
}

// defaultJumpTokenPath resolves ~/.claude/secrets/jump-token, the file
// claude-supervisor's jump-link.py reads. The path is shared rather than
// duplicated so the board and the managers' handovers cannot drift onto
// different tokens.
func defaultJumpTokenPath(ctx context.Context) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.Wrap(ctx, err, "resolve home dir failed")
	}
	return filepath.Join(home, ".claude", "secrets", "jump-token"), nil
}

// createJumpTokenReader builds the reader the page and the redirect share.
//
// ⚠️ An unresolvable path is not fatal. The page then renders no Jump button
// and the redirect refuses, which is the same state as a host with no
// fleet-jump server — taking the store down over an optional affordance would
// be the wrong trade, exactly as it is for the provenance directories.
func (a *application) createJumpTokenReader(ctx context.Context) pkg.JumpTokenReader {
	path := a.JumpTokenPath
	if path == "" {
		resolved, err := defaultJumpTokenPath(ctx)
		if err != nil {
			glog.Warningf("resolve jump token path failed: %v", err)
		}
		path = resolved
	}
	return pkg.NewJumpTokenReader(path)
}

// createPaneActivator builds the capability both jump routes go through.
//
// ⚠️ The lister is passed in rather than built here, because the same listing
// already serves the provenance resolver: two listers would be two subprocess
// paths whose failure semantics could drift, and the activator's whole
// correctness rests on resolving a pane against the LIVE list before touching
// the terminal.
func (a *application) createPaneActivator(panes pkg.PaneLister) pkg.PaneActivator {
	return pkg.NewWeztermPaneActivator(panes)
}

// isLoopbackListen reports whether a `host:port` listen address binds to a
// loopback interface. It is the gate on mounting the pprof endpoints.
//
// ⚠️ An empty host (":18080") is NOT loopback — it binds every interface — and
// `net.SplitHostPort` returns it as "", so it is refused explicitly rather than
// read as "unspecified, therefore local". A malformed or unresolvable address is
// likewise false: the caller's failure mode for "cannot prove loopback" is to
// withhold the debug surface, not to expose it.
//
// ⚠️ The name `localhost` is RESOLVED rather than trusted. A hosts file or
// resolver mapping it to a routable address would otherwise make this report
// loopback while `libhttp.NewServer` binds publicly — publishing argv, which is
// the exact failure this gate exists to prevent. The lookup is affordable
// because registration happens once per process, not per request.
func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		resolved, resolveErr := net.ResolveIPAddr("ip", host)
		if resolveErr != nil {
			return false
		}
		ip = resolved.IP
	}
	return ip.IsLoopback()
}

// registerPprofIfLoopback mounts the pprof endpoints on router when listen is a
// loopback address, and reports whether it did.
//
// ⚠️ It is a named function rather than an inline `if` at the call site so the
// gate and the registration can be exercised together against a real router.
// The failure this guards is silent in both directions — a gate that wrongly
// reports "not loopback" disables profiling in production with only a log line,
// and a registration that silently no-ops looks identical to a working one
// until someone tries to take a profile.
func registerPprofIfLoopback(router *mux.Router, listen string) bool {
	if !isLoopbackListen(listen) {
		glog.Warningf(
			"pprof endpoints NOT mounted: listen address %q is not loopback, and /debug/pprof/cmdline would publish this process's argv (which can carry -attention-store-token) to every interface bound",
			listen,
		)
		return false
	}
	// Logged on the mounted branch too, so both halves of the gate are
	// diagnosable from default-verbosity logs — the skip already logs, and a
	// silent success reads identically to a registration that never ran.
	glog.Infof("pprof endpoints mounted on loopback listen address %q", listen)
	libhttp.RegisterPprof(router)
	return true
}

func (a *application) createHTTPServer(
	sentryClient libsentry.Client,
	db libkv.DB,
	deps storeDeps,
	gate handler.StartupGate,
) run.Func {
	store, notifier := deps.store, deps.notifier
	boardMetrics, livenessChecker := deps.boardMetrics, deps.livenessChecker
	return func(ctx context.Context) error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		// Hoisted rather than inlined into the handler call below, matching how
		// the store is built once in Run and passed down. Two constructors
		// nested at a call site read as wiring that happened by accident.
		//
		// ⚠️ One pane lister, two consumers. The provenance resolver reads it to
		// decide whether a row has a jump target, and the activator reads it to
		// refuse a stale pane id before touching the terminal. Two listers would
		// be two subprocess paths whose failure semantics could drift — and the
		// activator's correctness rests on resolving against the LIVE list.
		panes := pkg.NewWeztermPaneLister(libtime.NewCurrentDateTime())
		// ⚠️ One index, three consumers: the store computes every item's target
		// from it, the resolver reads it on every render, and the watcher
		// rebuilds it on every vault change. It is built in the `build-task-index`
		// init step before the store, and handed down through storeDeps — two
		// indexes would be two independent maps that could disagree about the
		// same session.
		tasks := deps.tasks
		watcher := pkg.NewTaskIndexWatcher(tasks, a.VaultDir)
		// ⚠️ One ledger store, two consumers: the /api/1.0/session-ledger
		// endpoints read and write it, and the provenance resolver reads it to
		// decide a session's headless / interactive mode. Constructed HERE, once,
		// for the same reason the index above is: the store shares this process's
		// single BoltDB handle, so a second NewSessionLedgerStore over the same db
		// would be a second handle on the same file — which BoltDB refuses with a
		// lock timeout rather than a readable error — and two stores would also be
		// two views that could disagree about the same session.
		sessionLedger := pkg.NewSessionLedgerStore(db)
		provenance := a.createProvenanceResolver(ctx, panes, tasks, sessionLedger, livenessChecker)
		jumpTokens := a.createJumpTokenReader(ctx)
		activator := a.createPaneActivator(panes)

		// Read once, from the binary's own build info, and handed to the page so
		// its footer can answer "which build am I looking at" from the surface the
		// operator is already reading.
		//
		// ⚠️ Read HERE rather than inside the handler, for the same reason the
		// store is built once in Run: it is a constant of the process, and a
		// handler that re-read it per request would re-derive a constant while
		// making the footer untestable.
		//
		// ⚠️ Deliberately NOT read from the repo. A repo read at render time
		// answers "which commit is the checkout at" — a different question, and
		// one that agrees with the binary right up until the two diverge, which is
		// exactly when the footer has to be right.
		buildIdentity := buildidentity.Read()

		router := mux.NewRouter()
		// pprof is mounted first, ahead of every business route. Gorilla mux
		// matches in registration order and these are PathPrefix routes: the `/`
		// page route below is an exact Path and so would not shadow them, but
		// registering the debug block first removes the question rather than
		// relying on that distinction holding as routes are added.
		//
		// ⚠️ Mounted ONLY on a loopback listen address. The endpoints are
		// unauthenticated, and `/cmdline` publishes this process's argv — and
		// `AttentionStoreToken` is declared `arg:"attention-store-token"`
		// alongside its env backing, so a plist passing the bearer token on argv
		// would publish it to whoever can reach the listener. Loopback binding is
		// what makes the debug surface acceptable, so an address that is not
		// loopback does not get it: it logs and skips rather than silently
		// widening the exposure. A non-loopback deployment can still take a
		// profile, but has to build an instrumented instance to do it — the cost
		// this gate accepts in exchange for never publishing argv.
		registerPprofIfLoopback(router, a.Listen)
		registerAdminRoutes(ctx, router, db, cancel, sentryClient)
		// The Jump button's target: a path on this board, answered in-process.
		// Registered ahead of the page's own route, and GET/HEAD only, because a
		// navigation rather than a business call.
		router.Path("/jump/{itemID}").
			Methods(http.MethodGet, http.MethodHead).
			Handler(factory.CreateAttentionJumpHandler(store, provenance, activator))
		if err := a.registerBoardRoutes(ctx, router, deps, provenance, buildIdentity); err != nil {
			return err
		}

		// Business routes live under /api/1.0/, never in the admin block above.
		// The claim store rides alongside the item store: it is what tells a
		// board answer whether a hook invocation is still waiting for it. The
		// liveness checker is what the answerer observation derives from.
		registerAttentionAPIRoutes(
			router,
			store,
			deps.claims,
			a.TTSURL,
			deps.livenessChecker,
			deps.boardToken,
			deps.childTokens,
			deps.spawnerToken,
		)
		a.registerWhoNeedsMeRoute(ctx, router, store, provenance, panes)

		// The watcher's cycle-duration ingest.
		//
		// ⚠️ Registered on THIS router only, deliberately not inside
		// registerAttentionAPIRoutes — the same reason the heartbeat surface below
		// is kept out of it. That function is shared with the cluster-reachable
		// bearer-token listener, and this endpoint is written by a process on this
		// host over loopback, once per cycle. Serving it remotely would widen the
		// surface for a measurement that can only ever originate here.
		router.Path("/api/1.0/metrics/watcher-cycle").
			Methods(http.MethodPost).
			Handler(factory.CreateAttentionWatcherCycleHandler(boardMetrics))

		// The session-heartbeat surface.
		//
		// ⚠️ It is registered on THIS router only, deliberately not inside
		// registerAttentionAPIRoutes. That function is shared with the
		// cluster-reachable bearer-token listener, and this task's scope is local
		// and headless liveness only — the store is a directory on this host, so
		// serving it on a remote-reachable listener would widen the surface
		// without widening what the store can actually answer. The pod task that
		// adds a non-Mac poster owns that decision.
		sessionHeartbeatStore, sessionHeartbeatWindow, err := a.createSessionHeartbeatStore(ctx)
		if err != nil {
			return err
		}
		registerSessionHeartbeatRoutes(router, sessionHeartbeatStore, sessionHeartbeatWindow)

		// The session-record surface — stage 1 of the session-state model.
		//
		// ⚠️ Registered on THIS router only, for the same reason the heartbeat
		// surface above is: the store is a directory on this host, and the
		// bearer-token listener is reachable from the cluster. Serving a local
		// store remotely would widen the surface without widening what it can
		// answer.
		//
		// ⚠️ The freshness window is the HEARTBEAT's, deliberately. The contract
		// states the record's window "matches today's shipped
		// SESSION_HEARTBEAT_WINDOW (default 60s)", so stage 1 changes no reader's
		// timing and a second config field would be a second number that could
		// drift from the first.
		sessionRecordNotifier := pkg.NewAttentionChangeNotifier()
		sessionRecordRetention, err := parseSessionHeartbeatRetention(
			ctx, a.SessionHeartbeatRetention,
		)
		if err != nil {
			return err
		}
		sessionRecordStore := pkg.NewSessionRecordStore(
			filepath.Join(a.DataDir, "session-record"),
			libtime.NewCurrentDateTime(),
			*sessionRecordRetention,
			sessionRecordNotifier,
		)
		registerSessionRecordRoutes(
			router,
			sessionRecordStore,
			sessionRecordNotifier,
			pkg.NewSessionRecordProjector(
				libtime.NewCurrentDateTime(), sessionHeartbeatWindow,
			),
			deps.childTokens,
		)

		// The spawn ledger. ⚠️ It shares this process's single BoltDB handle
		// rather than opening its own: a second handle on the same file is what
		// BoltDB refuses, and the refusal arrives as a lock timeout rather than a
		// readable error. The bucket is separate from the attention items', so
		// the two lifetimes stay independent.
		registerSessionLedgerRoutes(router, sessionLedger)

		// ⚠️ Two listeners, one process — this is the fold's whole claim, and it
		// is why SC1's evidence is `lsof` naming ONE pid on both ports. Both run
		// under one context, so a failure in either takes the process down and
		// launchd restarts both: a half-up state — board serving, jumps dead — is
		// exactly the two-lifecycle problem the fold exists to remove.
		// Twelve slots, not two: the legacy jump listener is a second long-running
		// function under the same context, the bearer-token-gated business-API
		// listener a third, the task index watcher a fourth, the answered sweep
		// a fifth, the session-heartbeat watcher a sixth, the metrics push job a
		// seventh, the class-D refusal watch an eighth, the fleet-digest notify
		// job a ninth, the heartbeat 48 h watch a tenth, the sweep-gate notify
		// job an eleventh, the unforwarded-closers check a twelfth, and the seven
		// attention-watcher jobs (prune, ingest, answer delivery, menu answers, the
		// routine-gate settle arm, expired manager holds and the context crossing
		// scan) the remaining seven — twenty in total, the session-record watcher
		// being the twentieth. The board listener itself
		// left the runner when it moved ahead of init (runBoardListener); it still
		// shares the process context through service.Run, so a failure in either
		// half still takes the whole process down.
		//
		// ⚠️ It does NOT share the listeners' failure semantics, and saying so here
		// matters because the difference is deliberate: the sweep returns nil on
		// cancellation and logs-and-continues on a failed sweep, because a sweep
		// that fails costs decode work and loses nothing — taking the process down
		// for it would drop the board over something the board survives. The third
		// slot is for the goroutine, not for a shared failure path. The watcher's
		// slot is the same story: it returns nil on cancellation and logs-and-
		// continues when it cannot watch at all, because an unwatchable vault
		// costs a slower index and loses nothing. The metrics push slot is the same
		// story again: it returns nil on cancellation and logs-and-continues on a
		// failed cycle, because a push that fails costs one interval of dashboard
		// freshness and loses nothing — and the class-D refusal watch shares it.
		// The fleet-digest notify job shares it for the same reason: a missed tick
		// costs one interval of fleet watching — and the heartbeat 48 h watch
		// shares it too, where a missed tick costs one interval of window
		// tracking. The sweep-gate notify job shares it as well: a missed subject
		// costs one interval of digest watching and loses nothing, which is why its
		// pass walks every subject and logs a failure rather than returning one.
		// The unforwarded-closers check shares it too: a failed scan costs one
		// interval of loss counting and loses nothing, so it logs action=error and
		// keeps ticking.
		// ⚠️ The capacity must EXCEED the number of `runner.Add` sites reachable
		// from here in the MAXIMAL configuration (twenty-three: twenty in main.go
		// plus one each in manager_wake_wiring.go, compact_trio_wiring.go and
		// watcher_reaper_wiring.go — settle arm, jump listener, store API listener
		// and watcher reaper all enabled; the stage-delta backfill job is the
		// twentieth in main.go), not equal it. The runner buffers
		// `make(chan Func, maxConcurrent)` and `Add` blocks before `Run` drains,
		// so a full buffer hangs startup with no log line — one spare slot is the
		// margin, as 6→7, 10→11 and 12→19 before it. Count the sites, not the
		// arms a test host happens to enable: the watcher reaper filled a
		// capacity of twenty on the live board while every narrower test host
		// started fine (deploy rolled back, 2026-11-20).
		runner := run.NewConcurrentRunner(25)
		defer runner.Close()

		// The board listener itself is NOT a runner slot: it was bound before
		// init by runBoardListener, and the gate hands it this router below.
		beginStartJobs(gate)
		if err := a.addLegacyJumpListener(ctx, runner, jumpTokens, activator); err != nil {
			return err
		}
		if err := a.addAttentionStoreAPIListener(ctx, runner, store, deps.claims); err != nil {
			return err
		}
		// ⚠️ Registered on every host, the cluster backend included: both serve the
		// stage-delta collector, and the fill must never fall back onto its scrape
		// path. A store whose marker is already set returns at once.
		runner.Add(ctx, pkg.NewStageDeltaBackfillJob(
			store,
			libtime.NewCurrentDateTime(),
			pkg.StageDeltaBackfillRetryInterval,
		).Run)
		runner.Add(ctx, watcher.Run)

		if err := a.addMaintenanceJobs(ctx, runner, store, panes, livenessChecker, provenance,
			sessionLedger, notifier, sessionHeartbeatStore, sessionRecordStore, tasks,
			deps.claims); err != nil {
			return err
		}

		a.openGate(gate, router)
		return runner.Run(ctx)
	}
}

// addMaintenanceJobs registers the answered sweep and the in-process jobs.
//
// It exists for length alone: createHTTPServer sits at the linter's bound, and
// the two registrations it groups keep their own rationale on their own methods.
func (a *application) addMaintenanceJobs(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	panes pkg.PaneLister,
	liveness pkg.SessionLivenessChecker,
	provenance pkg.ProvenanceResolver,
	sessionLedger pkg.SessionLedgerStore,
	notifier pkg.AttentionChangeNotifier,
	sessionHeartbeatStore pkg.SessionHeartbeatService,
	sessionRecordStore pkg.SessionRecordService,
	tasks pkg.TaskIndex,
	claims pkg.ClaimStore,
) error {
	if err := a.addAnsweredSweep(ctx, runner, store); err != nil {
		return err
	}
	// ⚠️ The heartbeat store's watcher registers from here rather than from
	// createHTTPServer: it is an in-process job like the rest, and
	// createHTTPServer sits at the linter's length bound — the same reason this
	// method exists. It is the read path's whole point: it keeps the snapshot
	// current OFF the request path, so a loaded host cannot make a liveness read
	// serialise behind 1,600 file reads.
	//
	// ⚠️ Probe mode skips it: it reads the supervisor's live store on this host,
	// and an isolated probe must read nothing outside its own datadir. The
	// heartbeat routes still serve, from an empty snapshot.
	if !a.ProbeMode {
		runner.Add(ctx, sessionHeartbeatStore.Run)
	}
	// ⚠️ The record store's watcher, registered the same way and skipped in probe
	// mode for the same reason: it keeps the read snapshot current OFF the request
	// path, so a loaded host cannot make a record read serialise behind a
	// directory scan. Probe mode reads nothing outside its own datadir, and its
	// routes still serve from an empty snapshot.
	if !a.ProbeMode {
		runner.Add(ctx, sessionRecordStore.Run)
	}
	return a.addInProcessJobs(
		ctx, runner, store, panes, liveness, provenance, sessionLedger, notifier,
		sessionHeartbeatStore, tasks, claims,
	)
}

// addAnsweredSweep registers the sweep that closes answered items past their
// max age, which is what keeps the live index bounded.
//
// ⚠️ The index admits `answered` items — liveIndexWorthy is
// `State != ClosedState` — so an answered item that is never closed is decoded
// on every read for the life of the store. Measured 2026-10-03: 2,547 answered
// against 16 open, so every read decoded ~2,563 items and ~3.4 MB to return 16,
// on an API every supervisor polls twice every 2 s.
func (a *application) addAnsweredSweep(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
) error {
	answeredMaxAge, err := parseAnsweredMaxAge(ctx, a.AnsweredMaxAge)
	if err != nil {
		return errors.Wrap(ctx, err, "parse answered max age failed")
	}
	runner.Add(ctx, runAnsweredSweep(store, answeredMaxAge, answeredSweepInterval))
	// ⚠️ Registered beside the sweep rather than inside it: both are periodic
	// maintenance over the same live index, but they answer different questions
	// (what may leave, what must stay) and one must not be skippable by the other
	// returning early. Separate tickers also keep each pass's deadline its own.
	runner.Add(ctx, runExpiryRenewal(store, answeredSweepInterval))
	return nil
}

// addInProcessJobs registers the jobs that run inside this process rather than
// as a launchd tick.
//
// ⚠️ The first two are in-process for the same reason: each replaced a separate
// process whose only effects were inside THIS process — the push reads the
// registry this process serves, and the watch writes a card into this process's
// store. A loopback hop between two halves of one process is a dependency that
// can fail for reasons neither half controls.
//
// ⚠️ The fleet-digest notify job is here for a DIFFERENT reason, and the
// difference is worth stating because its effects are not local: it keeps its
// engine and its publish as external commands, so what moves in-process is only
// the tick. A 60 s launchd interval became a slot in a supervised service that
// already restarts as one unit — one lifecycle to observe instead of two, with
// the engine's rules and the publish's credential left exactly where they were.
//
// It is a method rather than three blocks in createHTTPServer because that
// function sits at the linter's length bound, and each job's comment explains a
// decision that belongs beside the job.
func (a *application) addInProcessJobs(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	panes pkg.PaneLister,
	liveness pkg.SessionLivenessChecker,
	provenance pkg.ProvenanceResolver,
	sessionLedger pkg.SessionLedgerStore,
	notifier pkg.AttentionChangeNotifier,
	heartbeats pkg.SessionHeartbeatStore,
	tasks pkg.TaskIndex,
	claims pkg.ClaimStore,
) error {
	if a.ProbeMode {
		a.addProbeModeJobs(ctx, runner, store, tasks)
		return nil
	}
	runner.Add(ctx, pkg.NewMetricsPushJob(
		prometheus.DefaultGatherer,
		pkg.MetricsPushDefaultEndpoint,
		pkg.MetricsPushDefaultInterval,
		pkg.NewTeamVaultMetricsPushCredentials(),
		&http.Client{Timeout: metricsPushHTTPTimeout},
		libtime.NewCurrentDateTime(),
	))

	// ⚠️ The transcript root, state directory and plugin cache the watch reads
	// are the paths the launchd job used, resolved by the constructor: an
	// unresolvable home directory is an error rather than a watch armed on a
	// guessed path, which would scan nothing and look exactly like a quiet one.
	classDRefusalWatch, err := pkg.NewDefaultClassDRefusalWatchJob(ctx, store)
	if err != nil {
		return errors.Wrap(ctx, err, "create class-d refusal watch job failed")
	}
	runner.Add(ctx, classDRefusalWatch)

	// ⚠️ The engine script, the write script and the state directory are the
	// paths the launchd job used, resolved by the constructor: an unresolvable
	// home directory is an error rather than a job armed on a guessed path, which
	// would check nothing and look exactly like a healthy fleet.
	fleetDigestNotify, err := pkg.NewDefaultFleetDigestNotifyJob(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "create fleet digest notify job failed")
	}
	runner.Add(ctx, fleetDigestNotify)

	// ⚠️ The prod kubeconfig and the state directory are the paths the launchd
	// job used, resolved by the constructor: an unresolvable home directory is an
	// error rather than a watch armed on a guessed path, which would read nothing
	// and look exactly like a quiet window. Its cards go to THIS process's store,
	// so the push is the whole delivery — no second hop.
	heartbeat48hWatch, err := pkg.NewDefaultHeartbeat48hWatchJob(ctx, store)
	if err != nil {
		return errors.Wrap(ctx, err, "create heartbeat 48h watch job failed")
	}
	runner.Add(ctx, heartbeat48hWatch)

	// ⚠️ The subject enumerator, the gate, the classifier, the prod write script
	// and the card poster are the paths the launchd job used, resolved by the
	// constructor: an unresolvable home directory is an error rather than a job
	// armed on a guessed path, which would tick nothing and look exactly like a
	// quiet pass. The gate's rules stay in the Personal vault and ~/.claude —
	// only the 3600 s lifecycle moves in here.
	sweepGateNotify, err := pkg.NewDefaultSweepGateNotifyJob(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "create sweep gate notify job failed")
	}
	runner.Add(ctx, sweepGateNotify)

	// The unforwarded-closers check is in-process for the fleet-digest reason:
	// what moves is only the tick. It re-reads state this process already owns
	// and writes its count as a log line, so there is no second lifecycle to
	// deploy, version or observe.
	a.addUnforwardedClosersJob(ctx, runner, store, liveness)
	// ⚠️ The attention-watcher jobs register from here rather than from the caller
	// for the same reason this method exists at all: createHTTPServer sits at the
	// linter's length bound, and each job's rationale belongs beside the job.
	return a.addAttentionWatcherJobs(
		ctx, runner, store, panes, liveness, provenance, sessionLedger, notifier,
		heartbeats, tasks, claims,
	)
}

// addAttentionWatcherDeliveryJob registers the answer-delivery arm: the one job
// that carries an answered card toward its session.
//
// ⚠️ It is a function rather than an inline call because addAttentionWatcherJobs
// sits at the linter's length bound, and the registration's argument list is the
// part that grows.
func addAttentionWatcherDeliveryJob(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	carrier pkg.PaneCarrier,
	headless pkg.HeadlessAnswerDeliverer,
	signaller pkg.AnsweredSignaller,
	claims pkg.ClaimStore,
) {
	runner.Add(ctx, pkg.NewAttentionWatcherJob(
		store,
		carrier,
		headless,
		pkg.AttentionWatcherDeliveryInterval,
		libtime.NewCurrentDateTime(),
		pkg.WithAttentionWatcherSignaller(signaller),
		pkg.WithAttentionWatcherClaims(claims),
	).Run)
}

// addAttentionWatcherJobs registers the jobs ported from the Python
// attention-watcher: event ingest, event prune, answer delivery, menu answers,
// the routine-gate settle arm, expired manager holds, the context crossing scan
// and the manager wake.
//
// ⚠️ They are registered TOGETHER, and that is the point of the port: each
// replaced a phase of one long-running Python process, and wiring a subset
// would leave two writers on the same books — the dual-delivery window the
// plist unload exists to close. Their intervals are the Python's own, exported
// beside each job rather than re-tuned here, so a divergence is visible at the
// constant instead of buried in this call site.
func (a *application) addAttentionWatcherJobs(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	panes pkg.PaneLister,
	liveness pkg.SessionLivenessChecker,
	provenance pkg.ProvenanceResolver,
	sessionLedger pkg.SessionLedgerStore,
	notifier pkg.AttentionChangeNotifier,
	heartbeats pkg.SessionHeartbeatStore,
	tasks pkg.TaskIndex,
	claims pkg.ClaimStore,
) error {
	stateDir, contextDir, transcriptRoot, err := a.attentionWatcherDirs(ctx)
	if err != nil {
		return err
	}
	// One pane text writer, three consumers: the carrier types into a pane, the
	// menu arm sends its key sequence, and the settle arm reads a session's tty.
	// Two writers would be two subprocess paths whose failure semantics could
	// drift — the same reason the pane lister is built once above.
	writer := pkg.NewWeztermPaneTextWriter(panes)
	carrier := pkg.NewPaneCarrier(
		writer,
		pkg.NewTranscriptReader(transcriptRoot),
		store,
	)
	// One store sink, two consumers: the ingest job forwards hook events and the
	// hold-release arm posts an expired gate. A second sink would be a second
	// mapping from the same event onto the same schema.
	// A question card is answered by a keystroke in the asking session's pane,
	// so a pane-less producer gets no card; a missing row keeps it.
	// ⚠️ ONE wrapper client, three consumers — see attentionWrapperClient.
	wrapper := a.attentionWrapperClient()
	sink := a.attentionSink(
		ctx, runner, store, sessionLedger, liveness, stateDir, contextDir, wrapper,
	)

	runner.Add(ctx, pkg.NewEventPruneJob(
		stateDir,
		pkg.EventPruneRetain,
		pkg.EventPruneInterval,
		libtime.NewCurrentDateTime(),
	).Run)
	runner.Add(ctx, pkg.NewEventIngestJob(
		stateDir,
		sink,
		// The class-3 filter: a closer naming a task the vault already finished is
		// consumed instead of raising a card. It reads the same single vault root the
		// task index reads, and fails open — an unreadable vault suppresses nothing.
		pkg.NewFinishedTaskFilter(pkg.NewCompletedTaskSource(a.VaultDir)),
		pkg.EventIngestInterval,
	).Run)
	// The ANSWERED line goes to the process's own stdout because that is where
	// the Python watcher's `ANSWERED <id>` line came from. ONE signaller serves
	// all four arms, so the vocabulary and the in-process dedupe map are shared.
	signaller := pkg.NewAnsweredSignaller(pkg.NewAnsweredSignalRecorder(os.Stdout))
	// The headless delivery arm carries an answer into a session with no pane,
	// which is the normal shape for every `sdk-cli` worker. Its cwd and task come
	// from the item's own provenance, resolved through the SAME resolver the board
	// renders from, so the turn cannot name a task the board does not show.
	headless := pkg.NewHeadlessAnswerDelivery(
		store,
		wrapper,
		pkg.NewProvenanceAnswerContext(provenance),
		libtime.NewCurrentDateTime(),
		pkg.WithHeadlessAnswerSignaller(signaller),
	)
	addAttentionWatcherDeliveryJob(ctx, runner, store, carrier, headless, signaller, claims)
	runner.Add(ctx, pkg.NewMenuAnswerJob(
		store,
		carrier,
		writer,
		pkg.MenuAnswerInterval,
		pkg.WithMenuAnswerHeadlessDelivery(headless),
		pkg.WithMenuAnswerSignaller(signaller),
	).Run)
	// ⚠️ An empty wrapper URL leaves the arm unregistered rather than failing
	// startup: a host with no claude-wrapper has no routine gates to settle, and
	// refusing to boot over it would take the board down for a job with nothing
	// to do.
	if a.AttentionWrapperURL != "" {
		runner.Add(ctx, pkg.NewRoutineGateSettleJob(
			store,
			wrapper,
			pkg.NewDefaultRoutinePolicy(a.AttentionRoutineBashClassifier),
			writer,
			pkg.RoutineGateSettleInterval,
			libtime.NewCurrentDateTime(),
			pkg.WithRoutineGateSettleSignaller(signaller),
		).Run)
	}
	// ⚠️ There is no hold arm and no hold book: a manager-answerable card is
	// never withheld. It is posted at once carrying its `target` and
	// `escalate_at`, the manager's feed renders it, and the deadline climbs it a
	// tier while it stays open. A card that is never withheld cannot be lost in
	// a window.
	//
	a.addEscalationJob(ctx, runner, store, tasks)
	// The wake job is the second writer on the same books (the pane carrier the
	// delivery arm already types through), so it is registered HERE and not on the
	// cluster listener, where panes, the registry and the ledger do not exist.
	//
	// ⚠️ The transcript source attaches via OPTION, so registrations stay at one.
	// ⚠️ The goal scope is wired HERE and not left to the option's absence: an
	// exclusion that is never enabled is a no-op with a passing test, which is
	// exactly what a first review of this change found. A vault-less host still
	// gets the seam — NewGoalScope fails open on an empty dir, so every gate is
	// kept.
	runner.Add(ctx, pkg.NewManagerWakeJob(store, sessionLedger, provenance, carrier, notifier,
		libtime.NewCurrentDateTime(), pkg.NewManagerWakeEmissionLog(),
		a.managerWakeOptions(ctx, stateDir, transcriptRoot, heartbeats, tasks, liveness)...).Run)
	registerCompactTrio(ctx, runner, store, carrier, writer, transcriptRoot)
	a.addWatcherReaperJob(ctx, runner)

	a.logAttentionWatcherRegistration()
	return nil
}

// logAttentionWatcherRegistration records which arms this process registered.
//
// ⚠️ It answers ONLY "which arms are wired", never that one ran. A build proves
// the constructors compile, not that the runner starts them — and a registered
// arm still does nothing until something gives it work. The evidence that an
// arm ran is its own effect line, produced on the live service where there are
// items and panes.
func (a *application) logAttentionWatcherRegistration() {
	glog.V(2).Infof(
		"job=attention-watcher action=registered arms=prune,ingest,deliver,menu,headless,crossing,wake,compact-trio settle=%t",
		a.AttentionWrapperURL != "",
	)
}

// defaultAttentionContextDir resolves ~/.claude/state/context, the directory the
// statusline publishes one context-state file per session into.
func defaultAttentionContextDir(ctx context.Context) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.Wrap(ctx, err, "resolve home dir failed")
	}
	return filepath.Join(home, ".claude", "state", "context"), nil
}

// defaultTranscriptRoot resolves ~/.claude/projects, the directory Claude Code
// writes session transcripts into.
func defaultTranscriptRoot(ctx context.Context) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.Wrap(ctx, err, "resolve home dir failed")
	}
	return filepath.Join(home, ".claude", "projects"), nil
}

// answeredMaxAgeCeiling is the largest max age the store accepts.
//
// ⚠️ The lower bound protects verdicts; this upper bound protects the invariant
// the flag exists for. The max age is what keeps the live index bounded, so a
// very large value reinstates exactly the unbounded index this change removes.
// At the measured arrival rate — 2,547 answered over ~9.5 days, ~11/h — a day
// leaves ~264 items in the index, which is still small; a year would leave
// ~96,000 and be indistinguishable from having no bound at all.
const answeredMaxAgeCeiling = 24 * time.Hour

// parseAnsweredMaxAge validates the configured answered max age.
//
// ⚠️ Both bounds are load-bearing and neither is a formality. The sweep computes
// its cutoff as now minus maxAge, so a zero or negative value makes EVERY
// answered item due on the first tick and closes the whole backlog at once —
// destroying every verdict a consumer had not read yet, which is the exact
// outcome the max age exists to prevent. And an unbounded value reinstates the
// unbounded live index the max age exists to remove.
//
// It is a function rather than four inline statements so the bounds can be
// tested directly: the branch that rejects a zero is the highest-consequence
// line in this change, and it is unreachable from the HTTP path a spec would
// otherwise have to stand up.
func parseAnsweredMaxAge(ctx context.Context, raw string) (libtime.Duration, error) {
	maxAge, err := libtime.ParseDuration(ctx, raw)
	if err != nil {
		return 0, errors.Wrapf(ctx, err, "parse answered max age '%s' failed", raw)
	}
	if *maxAge <= 0 {
		return 0, errors.Errorf(ctx, "answered max age must be positive, got '%s'", raw)
	}
	if time.Duration(*maxAge) > answeredMaxAgeCeiling {
		return 0, errors.Errorf(
			ctx,
			"answered max age '%s' exceeds the %s ceiling, which would reinstate the unbounded live index the bound exists to remove",
			raw,
			answeredMaxAgeCeiling,
		)
	}
	return *maxAge, nil
}

// answeredSweepInterval is how often the store is asked to close answered items
// past their max age. It is short because the sweep is cheap when nothing is due
// — it scans the live index, which the bound itself keeps small — and a long
// interval would let a burst of answers sit in the index for a whole interval
// after their age had passed.
const answeredSweepInterval = time.Minute

// answeredSweepTimeout bounds one sweep. It is well under the interval so a slow
// sweep cannot push one tick into the next, and far above the few milliseconds a
// sweep of the bounded index actually takes.
const answeredSweepTimeout = 30 * time.Second

// metricsPushHTTPTimeout bounds one import POST. It is far above a healthy round
// trip and well under the five-minute push interval, so a stalled far end costs
// one cycle rather than pushing the next tick into the first.
const metricsPushHTTPTimeout = 60 * time.Second

// runAnsweredSweep closes answered items older than maxAge on a ticker.
//
// ⚠️ It runs in its own goroutine and calls the store's own Update — never a step
// inside a read, because the read path stays read-only.
// The interval is a parameter rather than the constant read directly, so a spec
// can drive the tick without waiting a minute for it — the loop's error-and-
// continue branch is otherwise unreachable in a test.
func runAnsweredSweep(
	store pkg.AttentionStore,
	maxAge libtime.Duration,
	interval time.Duration,
) run.Func {
	return func(ctx context.Context) error {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				// ⚠️ A deadline per tick, because the reasoning below assumes a sweep
				// always returns and a store call that never returns would make that
				// false: this loop would block for good, no further tick would fire,
				// ctx.Done() would be unreachable while the call is in flight, and the
				// bound this whole change installs would be silently disabled.
				//
				// It bounds what the store's own work may take and turns the failure
				// into a log line. It cannot pre-empt a bbolt transaction that has
				// already stopped honouring its context — bbolt checks the context as
				// it starts, not mid-commit — so for that one case a log is all that
				// can honestly be offered, and saying so is better than implying the
				// deadline guarantees the loop keeps ticking.
				sweepCtx, cancel := context.WithTimeout(ctx, answeredSweepTimeout)
				closed, err := store.SweepAnswered(sweepCtx, maxAge)
				cancel()
				if err != nil {
					// Logged, not fatal: a failed sweep costs decode work, it does
					// not lose an item, and taking the process down for it would
					// drop the board over something the board survives.
					glog.Errorf("sweep answered failed: %v", err)
					continue
				}
				if closed > 0 {
					glog.V(2).Infof(
						"swept %d items: answered past %s, or open rows repeating an already-answered ask",
						closed,
						time.Duration(maxAge),
					)
				}
			}
		}
	}
}

// runExpiryRenewal pushes the defaulted `expires_at` of every live producer's
// open items forward on a ticker.
//
// ⚠️ It exists so a session that is reaped and resumed hours later still finds
// its question — and the answer that landed on it — instead of losing both when
// the first push's 24 h ran out. `expires_at` stays the one clock that clears an
// item; this pass only moves it, and only for items whose deadline came from the
// store's own default. See pkg/attention-store-impl.go § RenewLive.
//
// ⚠️ It runs in its own goroutine and calls the store's own Update — never a step
// inside a read, because the read path stays read-only. The interval is a
// parameter rather than the constant read directly, so a spec can drive the tick
// without waiting a minute for it.
//
// ⚠️ It runs one pass at STARTUP, before entering the ticker, and the ordering is
// load-bearing. A read judges a legacy row that carries no `expires_at` against
// created_at + 24 h (see pkg § effectiveExpiresAt), so with the pass on the
// ticker alone a row older than that whose producer is alive would be swept by
// any read landing between process start and the first tick — the exact loss this
// loop exists to prevent. That window was one interval wide and is now zero.
func runExpiryRenewal(store pkg.AttentionStore, interval time.Duration) run.Func {
	return func(ctx context.Context) error {
		// A deadline per pass, startup included, and for the same reason as the
		// answered sweep: a store call that never returns would block this loop for
		// good, ctx.Done() would be unreachable while it is in flight, and the
		// renewal guarantee would be silently gone rather than degraded.
		renewOnce := func() {
			renewCtx, cancel := context.WithTimeout(ctx, answeredSweepTimeout)
			renewed, err := store.RenewLive(renewCtx)
			cancel()
			if err != nil {
				// Logged, not fatal, and never fatal at startup either: a failed pass
				// costs one interval of renewal, it loses nothing — the deadlines it
				// would have moved are still ahead of now — and taking the process down
				// would drop the board over something the board survives.
				glog.Errorf("renew live expiries failed: %v", err)
				return
			}
			if renewed > 0 {
				glog.V(2).Infof("renewed %d defaulted expiries", renewed)
			}
		}

		// The startup pass honours cancellation like a tick does: a cancelled context
		// means shutdown, so the pass is skipped rather than run against a dead
		// context. The ticker below must still be the thing that owns the interval —
		// nothing may depend on this pass having run for the loop to start.
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		renewOnce()

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				renewOnce()
			}
		}
	}
}

// registerAdminRoutes wires the board router's admin and diagnostics endpoints.
//
// ⚠️ Extracted from createHTTPServer for length alone — nothing here is new, and
// the grouping is the repo's own: `/healthz`, `/readiness`, `/metrics`, the
// store's reset routes, the log-level switch, `/gc` and the two probe handlers
// are operational surfaces rather than business ones. Keeping them out of the
// business-route block below is what makes the two kinds of route tellable
// apart at a glance, and it is why `/api/1.0/...` starts where it does.
func registerAdminRoutes(
	ctx context.Context,
	router *mux.Router,
	db libkv.DB,
	cancel context.CancelFunc,
	sentryClient libsentry.Client,
) {
	router.Path("/healthz").Handler(factory.CreateHealthzHandler())
	router.Path("/readiness").Handler(libhttp.NewPrintHandler("OK"))
	router.Path("/metrics").Handler(promhttp.Handler())
	router.Path("/resetdb").Handler(libkv.NewResetHandler(db, cancel))
	router.Path("/resetbucket/{BucketName}").Handler(libkv.NewResetBucketHandler(db, cancel))
	router.Path("/setloglevel/{level}").
		Handler(log.NewSetLoglevelHandler(ctx, log.NewLogLevelSetter(2, 5*time.Minute)))
	router.Path("/gc").Handler(libhttp.NewGarbageCollectorHandler())
	router.Path("/testloglevel").Handler(factory.CreateTestLoglevelHandler())
	router.Path("/sentryalert").Handler(factory.CreateSentryAlertHandler(sentryClient))
}

// addLegacyJumpListener registers the pane-addressed jump server, when one is
// configured.
//
// It is its own method rather than a block inside createHTTPServer because that
// function is already at the linter's length bound, and because the listener is
// a distinct concern: the board's router and this one share a process, an
// activator and a context, and nothing else.
//
// ⚠️ An empty address disables the listener, and that is a supported
// configuration rather than a degenerate one — it is the switch for the day the
// last `jump-link.py` consumer is re-pointed. It is logged rather than silent,
// so a jump link that stops working is traceable to the setting that disabled
// it instead of to a bug.
func (a *application) addLegacyJumpListener(
	ctx context.Context,
	runner run.ConcurrentRunner,
	jumpTokens pkg.JumpTokenReader,
	activator pkg.PaneActivator,
) error {
	if a.JumpListen == "" {
		glog.Warningf("legacy jump listener disabled (jump-listen is empty)")
		return nil
	}
	// A separate router, not the board's: a pane-addressed GET that any visited
	// page can fire has no business sharing an origin with the board's own API.
	// `/health` is carried over because the Python server it replaces answered
	// it, and a listener with no liveness probe is one that cannot be observed.
	legacyRouter := mux.NewRouter()
	legacyRouter.Path("/health").Handler(factory.CreateLegacyHealthHandler())
	legacyRouter.Path("/jump").
		Methods(http.MethodGet, http.MethodHead).
		Handler(factory.CreateLegacyJumpHandler(jumpTokens, activator))
	glog.V(2).Infof("starting legacy jump server listen on %s", a.JumpListen)
	runner.Add(ctx, libhttp.NewServer(a.JumpListen, legacyRouter).Run)
	return nil
}

// createAttentionStoreAPIHandler builds the second, cluster-reachable listener's
// handler.
//
// ⚠️ The bearer check applies to every route it registers: reaching the business
// API on this listener requires the token. The routes come from
// registerAttentionAPIRoutes — the same function the board's own router calls —
// so the two listeners cannot drift on the route inventory or on its
// load-bearing ordering.
//
// ⚠️ The check is applied with router.Use rather than by wrapping the returned
// router. gorilla/mux's Use middleware runs only for a route that matched, so a
// request to a path this listener does not serve (`/`, `/metrics`, `/healthz`,
// `/readiness`) falls through to mux's not-found handler and answers 404.
// Wrapping the whole router would answer 401 for `/` instead, which would mean
// this listener advertised a board it does not serve.
func (a *application) createAttentionStoreAPIHandler(
	store pkg.AttentionStore,
	claims pkg.ClaimStore,
	token string,
) http.Handler {
	router := mux.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return factory.CreateBearerTokenHandler(next, token)
	})
	// The second listener is already behind a bearer token, so the answerer
	// derivation has nothing to add here; nil keeps that explicit rather than
	// silently applying the board listener's rules to a gated surface.
	registerAttentionAPIRoutes(router, store, claims, a.TTSURL, nil, "", nil, "")
	return router
}

// addAttentionStoreAPIListener registers the second, cluster-reachable listener
// serving the business API behind a bearer token.
//
// ⚠️ An empty address or an empty token disables the listener, and both are
// supported configurations rather than degenerate ones: the store then serves
// exactly as it does today. The disable is logged rather than silent, so a
// client that stops reaching the store is traceable to the setting that disabled
// it instead of to a bug.
//
// ⚠️ The check is fail-closed: an unset token never falls back to serving the
// API unauthenticated on a non-loopback address. Both checks return before any
// runner.Add, so neither an unconfigured host nor a host with no token binds
// anything.
func (a *application) addAttentionStoreAPIListener(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	claims pkg.ClaimStore,
) error {
	if a.AttentionStoreListen == "" {
		glog.Warningf("attention store api listener disabled (attention-store-listen is empty)")
		return nil
	}
	if a.AttentionStoreToken == "" {
		glog.Warningf("attention store api listener disabled (attention-store-token is empty)")
		return nil
	}
	glog.V(2).Infof("starting attention store api server listen on %s", a.AttentionStoreListen)
	runner.Add(ctx, libhttp.NewServer(
		a.AttentionStoreListen,
		a.createAttentionStoreAPIHandler(store, claims, a.AttentionStoreToken),
	).Run)
	return nil
}
