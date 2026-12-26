// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/mxschmitt/playwright-go"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

const (
	// e2eSessionID is the session the fixture's registry entry carries. The
	// pushed items name it in their liveness_ref, so the store resolves them
	// live and renders them — see writeSessionRegistry for why this must be a
	// temp directory rather than the host's real registry.
	//
	// ⚠️ It must be a well-formed lowercase dashed UUID: the ledger row that
	// makes the fixture cards headless is posted through the running binary's
	// /api/1.0/session-ledger endpoint, and SessionLedgerEntry.Validate refuses
	// any other shape with a 400 — which would leave the fixture card with no
	// ledger row at all and turn the ledger-dependent assertions red.
	e2eSessionID = "11111111-1111-4111-8111-111111111111"
	// e2eTabSessionID is the SECOND fixture session, registered alongside the
	// first and recorded in the ledger with mode `interactive`. It exists so a
	// case can assert a tab worker's permission card without displacing the
	// headless one: the pair renders per-row, so the class needs a row of its
	// own rather than a mode flip on the shared session.
	//
	// ⚠️ It must be a well-formed lowercase dashed UUID for the same reason as
	// e2eSessionID — its ledger row goes through the same endpoint and the same
	// Validate.
	e2eTabSessionID = "22222222-2222-4222-8222-222222222222"
	// e2eProducerID is the producer every fixture item is pushed under.
	e2eProducerID = "e2e-producer"
	// hideNoneSelector and hideAllSelector are the two ends of the board's
	// three-level answered control: `none` shows every card, `all` (the
	// default) hides every answered card.
	hideNoneSelector = `button[data-hide-level="none"]`
	hideAllSelector  = `button[data-hide-level="all"]`
	// speakSelector is the read-aloud control, present only when -tts-url is set.
	speakSelector = "button[data-speak]"
	// infoToggleSelector is the card's info affordance — the `i` button at the
	// card's top right that reveals the panel below.
	infoToggleSelector = "button[data-info-toggle]"
	// infoPanelSelector is the panel the affordance reveals. It ships hidden in
	// the served markup, so only the browser's rendered state tells an open card
	// from a closed one.
	infoPanelSelector = "[data-info-panel]"
	// cornerXSelector is the card's whole skip affordance, pinned in the card's
	// top-right corner.
	cornerXSelector = "button[data-corner-x]"
	// jumpCornerSelector is the jump control in the corner. It is addressed by
	// class rather than by `data-jump`, because the disabled arm — the one a
	// fixture card renders, since no pane resolves in this harness — carries no
	// `data-jump` attribute.
	jumpCornerSelector = "button.jump-corner"
	// provenanceSelector is the card's navigation line. It renders only when a
	// navigation value resolved, so the harness's registry name is what makes it
	// present on a fixture card.
	provenanceSelector = ".provenance"
	// rowSelectorFmt addresses one board row by the item id the store assigned.
	rowSelectorFmt = `li.item[data-item-id=%q]`
	// staleSelector addresses the board's not-tracking state: the span the
	// stream's own onerror unhides. It ships hidden in every response, so a
	// healthy board and a dead one serve the same markup — only the browser's
	// rendered state tells them apart, which is why the case below reads it
	// with IsVisible rather than out of the served source.
	staleSelector = "[data-stream-stale]"
	// streamPattern is the board's live channel, as a route glob. Aborting it
	// is how a case makes the stream fail on purpose; removing the route is how
	// it lets the stream recover.
	streamPattern = "**/api/1.0/attention/stream"
	// speakPattern is one item's read-aloud endpoint, as a route glob.
	// Fulfilling it with an error is how the note cases produce a failure the
	// page has to render, and removing the route is how one of them lets the
	// retry succeed.
	//
	// Read-aloud is the action both note cases fail on purpose, and the choice
	// is load-bearing rather than arbitrary: it writes no item state, so a
	// successful retry produces no stream event and therefore no row swap. An
	// answer would, and the swap it causes races the fetch that reports the
	// outcome — which is the very race the second case asserts against, so it
	// must not be the case's own setup.
	speakPattern = "**/api/1.0/attention/*/speak"
	// answerPattern is one item's answer endpoint, as a route glob. The flag
	// case registers it to prove the flag form made no answer request: a flag
	// that reused the answer path would set answered_at and destroy the very
	// distinction the feature exists to create.
	answerPattern = "**/api/1.0/attention/*/answer"
	// failedNoteSelector is the class the page gives a note reporting a
	// failure, whichever of its helpers rendered it.
	failedNoteSelector = ".note.failed"
)

var (
	tmpRoot     string
	sessionsDir string
	binPath     string
	baseURL     string
	proc        *exec.Cmd
	tts         *ttsStub
	wrapper     *wrapperStub
	// permGateSeq numbers the permission cards a spec pushes per session, so each
	// card's RequestID tracks the wrapperStub's per-session counter (which
	// advances on each /answer). Reset per spec alongside wrapper.reset().
	permGateSeq map[string]int

	pw      *playwright.Playwright
	browser playwright.Browser
)

// ttsStub stands in for the tts server. The suite never calls it directly: the
// board's own speak control POSTs to the board, and the board proxies to /say.
// Recording here is what proves the click reached the server.
type ttsStub struct {
	server *httptest.Server

	mu   sync.Mutex
	says []string
}

func newTTSStub() *ttsStub {
	stub := &ttsStub{}
	stub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/say" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		stub.mu.Lock()
		stub.says = append(stub.says, body.Text)
		stub.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"message_id": "stub-message-1"})
	}))
	return stub
}

// utterances returns the texts the board forwarded to /say.
func (s *ttsStub) utterances() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.says...)
}

// reset clears the recorded utterances between specs.
func (s *ttsStub) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.says = nil
}

// wrapperStub stands in for the claude-wrapper the answer-delivery arm posts to.
//
// ⚠️ It exists so the suite exercises the PRODUCT's own delivery arm — the
// attentionWatcherJob and headlessAnswerDelivery, registered by
// `-probe-delivery-url` — with only the external sink stubbed. `deliveries`
// counts the answer/message requests that actually reached it, which is what
// SC2 reads: a probe-only shim that wrote `delivered` directly would leave it at
// zero.
//
// ⚠️ The pending question is per-session and ADVANCES on each answer rather than
// clearing. `AwaitRelease` only confirms a release when the wrapper stops naming
// the answered request; clearing to "no question" would also release, but then
// the NEXT card on the same session would probe `none` and be refused. Advancing
// keeps one card's release observable while leaving a fresh question for the next.
type wrapperStub struct {
	server *httptest.Server

	mu       sync.Mutex
	requests int            // answer + message calls that reached the stub
	pending  map[string]int // sessionID -> request counter (0 = none yet)
}

func newWrapperStub() *wrapperStub {
	stub := &wrapperStub{pending: map[string]int{}}
	stub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /api/1.0/sessions/<id>            (GET  = Probe)
		// /api/1.0/sessions/<id>/answer      (POST = AnswerViaWrapper)
		// /api/1.0/sessions/<id>/message     (POST = DeliverMessage)
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) < 4 || parts[0] != "api" || parts[2] != "sessions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		sessionID := parts[3]
		stub.mu.Lock()
		defer stub.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && len(parts) == 4:
			if stub.pending[sessionID] == 0 {
				stub.pending[sessionID] = 1
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": "running",
				"mode":  "headless",
				"question": map[string]string{
					"request_id": fmt.Sprintf("req-%s-%d", sessionID, stub.pending[sessionID]),
				},
			})
		case r.Method == http.MethodPost && len(parts) == 5 && parts[4] == "answer":
			stub.requests++
			stub.pending[sessionID]++
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && len(parts) == 5 && parts[4] == "message":
			stub.requests++
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	return stub
}

// deliveries returns how many answer/message requests reached the stub.
func (s *wrapperStub) deliveries() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// reset clears the request count and pending questions between specs.
func (s *wrapperStub) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = 0
	s.pending = map[string]int{}
}

// alignPending points the stub's pending question at the gate a permission card
// names, so a card left open by an earlier spec can still be delivered. The
// pending counter advances on every answer so AwaitRelease can confirm a
// release; a card pushed in an earlier spec still names the gate it was created
// for (req-<session>-1), which the stub has already moved past. Without the
// alignment the delivery arm retries "gate changed under the decision" until the
// next spec resets the stub — past the empty-state specs' 1 s Eventually timeout.
func (s *wrapperStub) alignPending(requestID string) {
	// requestID is "req-<session>-<n>", where the session id itself carries
	// hyphens, so split on the LAST hyphen.
	trimmed := strings.TrimPrefix(requestID, "req-")
	idx := strings.LastIndex(trimmed, "-")
	if idx <= 0 {
		return
	}
	sessionID := trimmed[:idx]
	var n int
	if _, err := fmt.Sscanf(trimmed[idx+1:], "%d", &n); err != nil || n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending[sessionID] = n
}

// writeSessionRegistry creates a hermetic session registry holding one live
// entry, and returns its directory.
//
// It is deliberately a temp directory rather than ~/.claude/sessions. The
// registry is the only thing that decides whether a pushed item renders, and an
// *unreadable* registry fails open — every session reads as live, every card
// renders, and the fixture would pass for a reason unrelated to what it claims
// to test. Seeding our own entry keeps the read exercised and the fixture
// independent of whichever host runs it.
func writeSessionRegistry(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// ⚠️ The `nameSource` is load-bearing, not decoration. Only a source of
	// `user` renders a session name (pkg/provenance.go's sessionNameSourceUser),
	// and the navigation line is the only place the session name appears — so
	// without it every fixture card renders no `.provenance` element and the
	// navigation case below has nothing to assert on.
	//
	// ⚠️ This changes the shared fixture for EVERY case in the suite, and that
	// is intended rather than incidental: the fixture cards gain a session-name
	// span in a navigation line, and no existing case asserts the absence of
	// one. The store, the row count, the panel contents, the tab strip, the
	// note cases and the answer shapes are all unaffected.
	entry := map[string]string{
		"sessionId":  e2eSessionID,
		"name":       "e2e",
		"nameSource": "user",
	}
	content, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "e2e.json"), content, 0o644); err != nil {
		return err
	}
	// The tab-worker fixture session, registered the same way. ⚠️ A SECOND file
	// rather than a second entry in the first: the registry read is one
	// `<pid>.json` per session, so an id without its own file reads as gone and
	// the item pushed against it would not render.
	tabEntry := map[string]string{
		"sessionId":  e2eTabSessionID,
		"name":       "e2e-tab",
		"nameSource": "user",
	}
	tabContent, err := json.Marshal(tabEntry)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "e2e-tab.json"), tabContent, 0o644)
}

// seedLedger posts one spawn-ledger row for the fixture session through the
// running binary's OWN HTTP endpoint.
//
// ⚠️ It must go through the endpoint rather than pre-seeding the BoltDB: the
// suite starts the real binary as a separate process against a temp datadir,
// so the test process cannot open that store's file. The endpoint shares the
// process's one BoltDB handle, which is exactly the production write path.
//
// ⚠️ The mode no longer decides whether a permission card renders its Allow /
// Deny pair: since 2026-10-16 the pair renders on every class, so the ledger
// decides nothing about the pair. The mode is still recorded, because the
// ledger is part of the fixture's provenance and a case may assert on it.
//
// ⚠️ The second half of the retired claim still holds in a different form:
// seeding a tab-worker record IN PLACE OF the headless one would still turn
// scenario 002-board-answer-shapes.md red — not because a tab worker renders no
// pair, but because of WHICH record it replaces. That is why the tab-worker
// class gets its OWN row (`e2eTabSessionID`, mode `interactive`) alongside the
// headless session, never in place of it.
func seedLedger(base, sessionID, mode string) error {
	body, err := json.Marshal(map[string]string{
		"session_id": sessionID,
		"mode":       mode,
		"cwd":        tmpRoot,
		"location":   "local",
		"spawned_at": time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return err
	}
	resp, err := http.Post(
		base+"api/1.0/session-ledger",
		"application/json",
		bytes.NewReader(body),
	)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf(
			"seed session ledger returned %d, want %d",
			resp.StatusCode,
			http.StatusOK,
		)
	}
	return nil
}

// freePort reserves a port by binding it and closing the listener. The gap
// between close and the binary's own bind is small and the start path retries.
func freePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

// buildBinary compiles the real binary. The suite drives what ships, not a
// re-implementation of it.
func buildBinary(repoRoot, out string) error {
	cmd := exec.Command("go", "build", "-o", out, ".")
	cmd.Dir = repoRoot
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	return cmd.Run()
}

// startBinary launches the real binary against the temp datadir and the
// hermetic registry, and waits for /healthz. The spawn ledger is NOT a flag any
// more — it is a bucket in the binary's own BoltDB, seeded through the
// /api/1.0/session-ledger endpoint once this returns (see seedLedger).
//
// ⚠️ `-probe-mode` is the harness's whole isolation, not a convenience. Without
// it the suite starts the FULL production job set against the operator's
// machine: the sweep-gate job publishes to prod and wakes managers, the metrics
// push reads TeamVault and pushes to the prod VictoriaMetrics, the heartbeat
// watch runs kubectl against nuke-prod, and the transcript/state jobs write
// under ~/.claude. That is not hypothetical — leaked e2e binaries did exactly
// this on 2026-12-04, and a "scratch" probe woke a real manager on 2026-12-10.
// `-datadir` isolates only the store; every other path is a setting this
// harness must set. Probe mode registers no outward job at all (see
// probe_mode_wiring.go), so the suite can only ever touch its own temp dir.
//
// ⚠️ The heartbeat directory is passed explicitly for the same reason: its
// default is the supervisor's live store, and a board read loads it. Probe mode
// skips the watcher, but the read path is a route rather than a job, so the
// directory itself has to be hermetic.
func startBinary(port int) error {
	proc = exec.Command(binPath,
		"-listen", fmt.Sprintf("127.0.0.1:%d", port),
		"-datadir", filepath.Join(tmpRoot, "data"),
		"-sessions-dir", sessionsDir,
		"-tts-url", tts.server.URL,
		// ⚠️ Registers the REAL answer-delivery arm against the stub wrapper, so
		// the suite exercises the product's own delivery path rather than a
		// probe-only settle shim. Without it `-probe-mode` skips the arm and every
		// held card stays open forever (see probe_mode_wiring.go).
		"-probe-delivery-url", wrapper.server.URL,
		// ⚠️ The wrapper URL is a SEPARATE default from the delivery URL: it points at
		// the operator's live claude-wrapper on 127.0.0.1:18090, which on a running Mac
		// is a real service. Unpinned, the suite's watcher probed and delivered through
		// the LIVE wrapper and its stub never saw the request — measured 2026-12-14:
		// 38 specs failed, cascading from one answer that never settled. The stub speaks
		// the same three routes (Probe, AnswerViaWrapper, DeliverMessage), so pinning it
		// here is the same hermeticity the other flags already give.
		"-attention-wrapper-url", wrapper.server.URL,
		"-attention-state-dir", filepath.Join(tmpRoot, "state"),
		"-session-heartbeat-dir", filepath.Join(tmpRoot, "heartbeats"),
		// ⚠️ Empty disables every vault-api read (main.go: `-vault-name` empty
		// disables them). Without it the binary defaults to
		// `-vault-api-url http://127.0.0.1:9091` and reads the OPERATOR'S vault:
		// the task-index init step then waits on that service, and on a host where
		// it is up but slow the binary never reaches ready — measured 2026-12-13,
		// `BeforeSuite` failed at 35 s with `binary did not become ready`, 0 of 67
		// specs run. On a host with no vault-api the connection is refused fast and
		// the step fails soft, which is why CI never showed this. The frontend
		// harness has passed `-vault-dir ""` all along (global-setup.ts:330).
		"-vault-dir", "",
		// Empty disables the legacy pane-addressed jump listener. It is passed
		// explicitly because its default is a real address (127.0.0.1:1337),
		// which the suite must not bind.
		"-jump-listen", "",
		"-probe-mode",
		"-v", "2",
	)
	// ⚠️ Its own process group, so AfterSuite can kill the whole tree. Probe
	// mode spawns no children, but a bare Kill leaves a helper or a re-exec'd
	// child behind the moment one appears — and the leaked parentless controller
	// binaries on 2026-12-04 are exactly what this prevents.
	proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	proc.Stdout, proc.Stderr = os.Stderr, os.Stderr
	if err := proc.Start(); err != nil {
		return err
	}
	baseURL = fmt.Sprintf("http://127.0.0.1:%d/", port)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return waitReady(baseURL, deadline)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("binary did not become healthy at %s", baseURL)
}

// waitReady polls /readiness until the binary's init steps have finished.
// /healthz answers 200 while the store is still opening, and every API route
// answers 503 {"status":"starting","step":…} until then, so seeding the ledger
// straight after /healthz raced that window.
//
// On timeout the error names the init step the startup gate last reported as
// pending and how long the wait ran — a bare "did not become ready" reads as a
// defect in the branch under test rather than an environment failure.
func waitReady(baseURL string, deadline time.Time) error {
	start := time.Now()
	step := ""
	for {
		resp, err := http.Get(baseURL + "readiness")
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			if readErr == nil {
				var starting struct {
					Step string `json:"step"`
				}
				if json.Unmarshal(body, &starting) == nil && starting.Step != "" {
					step = starting.Step
				}
			}
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if step != "" {
		return fmt.Errorf(
			"binary did not become ready at %s: init step %s still running after %s",
			baseURL, step, time.Since(start).Round(time.Millisecond),
		)
	}
	return fmt.Errorf("binary did not become ready at %s", baseURL)
}

var _ = BeforeSuite(func() {
	var err error

	repoRoot, err := filepath.Abs("..")
	Expect(err).NotTo(HaveOccurred())

	tmpRoot, err = os.MkdirTemp("", "attention-e2e-")
	Expect(err).NotTo(HaveOccurred())
	sessionsDir = filepath.Join(tmpRoot, "sessions")
	Expect(writeSessionRegistry(sessionsDir)).To(Succeed())

	tts = newTTSStub()
	wrapper = newWrapperStub()

	binPath = filepath.Join(tmpRoot, "attention-controller")
	Expect(buildBinary(repoRoot, binPath)).To(Succeed())

	port, err := freePort()
	Expect(err).NotTo(HaveOccurred())
	Expect(startBinary(port)).To(Succeed())

	// ⚠️ The ledger is seeded THROUGH THE RUNNING BINARY, not by writing a file
	// the test process owns: the binary holds its own BoltDB handle on the temp
	// datadir, so pre-seeding from here is impossible. Two rows, one per fixture
	// class — see seedLedger for why the tab-worker row is added rather than
	// substituted.
	Expect(seedLedger(baseURL, e2eSessionID, "headless")).To(Succeed())
	Expect(seedLedger(baseURL, e2eTabSessionID, "interactive")).To(Succeed())

	pw, err = playwright.Run()
	Expect(err).NotTo(HaveOccurred())
	browser, err = pw.Chromium.Launch()
	Expect(err).NotTo(HaveOccurred())
})

var _ = BeforeEach(func() {
	// ⚠️ Reset the wrapper stub per spec so a spec's delivery count is its own.
	// SC2 asserts `wrapper.deliveries()` after one answered permission card; without
	// this reset the counter accumulates across specs and the assertion is meaningless.
	wrapper.reset()
	permGateSeq = map[string]int{}
})

// nextPermGate returns the gate request id for the next permission card a spec
// pushes, in lockstep with wrapperStub's per-session counter: after the per-spec
// reset the stub's first Probe reports `req-<session>-1`, the next after an
// /answer reports `req-<session>-2`, and so on. A permission card must carry the
// id its gate will report at delivery time, or `deliverPermission` fails closed
// ("no gate request id") and the card never settles.
func nextPermGate(sessionID string) string {
	permGateSeq[sessionID]++
	return fmt.Sprintf("req-%s-%d", sessionID, permGateSeq[sessionID])
}

var _ = AfterSuite(func() {
	if browser != nil {
		_ = browser.Close()
	}
	if pw != nil {
		_ = pw.Stop()
	}
	if proc != nil && proc.Process != nil {
		// Kill the whole group, not just the direct child: the binary starts in
		// its own process group (see startBinary), so this also reaches anything
		// it spawned. A leaked binary is not merely wasteful — outside probe mode
		// it keeps publishing to prod, which is the 2026-12-04 incident.
		_ = syscall.Kill(-proc.Process.Pid, syscall.SIGKILL)
		_ = proc.Process.Kill()
		_, _ = proc.Process.Wait()
	}
	if tts != nil && tts.server != nil {
		tts.server.Close()
	}
	if wrapper != nil && wrapper.server != nil {
		wrapper.server.Close()
	}
	if tmpRoot != "" {
		_ = os.RemoveAll(tmpRoot)
	}
})

// --- helpers ---------------------------------------------------------------

// post sends a JSON body and returns the decoded response, failing the spec on
// any non-2xx.
func post(path string, body any) map[string]any {
	raw, err := json.Marshal(body)
	Expect(err).NotTo(HaveOccurred())
	resp, err := http.Post(
		baseURL+strings.TrimPrefix(path, "/"),
		"application/json",
		bytes.NewReader(raw),
	)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	content, _ := io.ReadAll(resp.Body)
	Expect(resp.StatusCode).To(BeNumerically(">=", 200), "POST %s: %s", path, string(content))
	Expect(resp.StatusCode).To(BeNumerically("<", 300), "POST %s: %s", path, string(content))
	var decoded map[string]any
	_ = json.Unmarshal(content, &decoded)
	return decoded
}

// push seeds one session-kind card and returns the item id the store assigned.
func push(payload, dedupKey string) string {
	return pushOfKind(payload, dedupKey, pkg.SessionProducerKind)
}

// pushOfKind seeds one card of the given producer kind. The kind is a parameter
// rather than a second helper because the board's filter reads exactly this
// field, so a spec about the filter has to be able to choose it.
//
// ⚠️ `OperatorOnly` is load-bearing, not decoration. The operator board renders
// only operator-targeted items (row C, a6c80c9), and a fixture session card with
// no goal subject resolves through ownership to `fleet` — the tier that owns
// unowned work. A fleet-targeted card is on the store and off the board, so the
// page's initial read comes back empty and no stream event ever names the row:
// every case that pushes a card and waits for it times out. Measured on a quiet
// CI runner 2026-12-12: 60/66 Go and 38/51 frontend specs red, with the push
// answering 2xx and `GET /api/1.0/attention/<id>` returning the item.
func pushOfKind(payload, dedupKey string, kind pkg.ProducerKind) string {
	request := pkg.PushRequest{
		ProducerID:      pkg.ProducerID(e2eProducerID),
		ProducerKind:    kind,
		LivenessRef:     pkg.LivenessRef("session:" + e2eSessionID),
		DedupKey:        pkg.DedupKey(dedupKey),
		InterruptClass:  pkg.InterruptClass("pick"),
		Payload:         pkg.Payload(payload),
		AnswerMechanism: pkg.MessageAnswerMechanism,
		// ⚠️ OperatorOnly, or the card never renders on this board. The board
		// keeps only operator-targeted items (`operatorTargetedItems`), and the
		// store routes a card from an UNOWNED session to the fleet — the fixture
		// session has no goal, no topic and no spawner, so `ownerTierOf` ends the
		// chain at `FleetTarget`. Without this the store accepts the push (201) and
		// every spec that waits for a row times out: measured 2026-12-11, 60 of 66
		// specs red on an untouched master for exactly this reason.
		OperatorOnly: true,
	}
	raw, err := json.Marshal(request)
	Expect(err).NotTo(HaveOccurred())
	resp, err := http.Post(baseURL+"api/1.0/attention", "application/json", bytes.NewReader(raw))
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	content, _ := io.ReadAll(resp.Body)
	Expect(resp.StatusCode).To(BeNumerically("<", 300), "push failed: %s", string(content))

	var decoded struct {
		ItemID string `json:"item_id"`
	}
	Expect(json.Unmarshal(content, &decoded)).To(Succeed())
	Expect(decoded.ItemID).NotTo(BeEmpty(), "push returned no item_id: %s", string(content))
	return decoded.ItemID
}

// pushQuestions pushes a two-question card, so the row renders a tab strip. The
// tab case needs one: a single-question item renders no tabs and cannot fail the
// way that case asserts.
//
// It is a second pusher rather than a parameter on push because every other case
// pushes a single-question card, and an option argument would put a branch in
// the path all of them take to serve one of them.
func pushQuestions(payload, dedupKey string) string {
	request := pkg.PushRequest{
		ProducerID:      pkg.ProducerID(e2eProducerID),
		ProducerKind:    pkg.SessionProducerKind,
		LivenessRef:     pkg.LivenessRef("session:" + e2eSessionID),
		DedupKey:        pkg.DedupKey(dedupKey),
		InterruptClass:  pkg.InterruptClass("pick"),
		Payload:         pkg.Payload(payload),
		AnswerMechanism: pkg.MessageAnswerMechanism,
		// OperatorOnly for the reason pushOfKind gives: an unowned fixture session
		// routes to the fleet, and the operator board renders only operator items.
		OperatorOnly: true,
		Questions: pkg.Questions{
			{
				Tab:         "Alpha",
				Payload:     pkg.Payload("e2e: the first question"),
				Cardinality: pkg.SingleAnswerCardinality,
				Options:     pkg.AnswerOptions{{Label: "a1"}, {Label: "a2"}},
			},
			{
				Tab:         "Beta",
				Payload:     pkg.Payload("e2e: the second question"),
				Cardinality: pkg.SingleAnswerCardinality,
				Options:     pkg.AnswerOptions{{Label: "b1"}, {Label: "b2"}},
			},
		},
	}
	raw, err := json.Marshal(request)
	Expect(err).NotTo(HaveOccurred())
	resp, err := http.Post(baseURL+"api/1.0/attention", "application/json", bytes.NewReader(raw))
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	content, _ := io.ReadAll(resp.Body)
	Expect(resp.StatusCode).To(BeNumerically("<", 300), "push failed: %s", string(content))

	var decoded struct {
		ItemID string `json:"item_id"`
	}
	Expect(json.Unmarshal(content, &decoded)).To(Succeed())
	Expect(decoded.ItemID).NotTo(BeEmpty(), "push returned no item_id: %s", string(content))
	return decoded.ItemID
}

// answer answers a card through the API, so the board learns about it over the
// SSE stream rather than from its own form handler.
//
// It posts the shape the card it is given requires. A card carrying `questions`
// takes one `answers` entry per question — the same shape the board's own form
// posts, and the shape the store insists on: a singular `answer` for such a card
// is rejected 409 by the guard in pkg/attention-item.go, which is correct and
// load-bearing. That guard exists because accepting the singular field would
// store an answer with no tab attached, so the producer reading `answers` back
// would find nothing for any question and the routing the questions exist to
// provide would be gone. The cleanup loops that call this over every open item
// reach question-bearing cards too, so the helper has to speak both shapes or
// those specs fail on the guard rather than on the thing they assert.
func answer(itemID string) {
	// An item that already carries an answer (store-held: open + answered_at)
	// rejects a second answer with 409; the cleanup loops that walk the open set
	// must skip it rather than fail on the guard.
	item := getItem(itemID)
	if item.AnsweredAt != nil {
		return
	}
	// ⚠️ A permission card must be answered with a decision, never text. The
	// store accepts a text answer on a permission card — validateAnswerRequest
	// checks only the answer shape — but the delivery arm refuses an answer
	// carrying no permission verdict ("the card carries no permission verdict
	// (decision )"), so the card stays HELD (open + answered_at) forever and
	// never leaves the open list. The cleanup loops that call this over every
	// open item reach permission cards an earlier spec left open (the held-answer
	// specs deliberately leave theirs open), so a text answer there leaks a card
	// the empty-state specs' Eventually(openItemIDs).Should(BeEmpty()) then waits
	// on until its 1 s timeout.
	if item.AnswerMechanism == pkg.PermissionAnswerMechanism {
		// ⚠️ The stub's pending question advances on every answer (so AwaitRelease
		// can confirm a release). A permission card left open by an earlier spec
		// still names the gate it was pushed with (req-<session>-1) while the stub
		// has moved past it, so the delivery arm retries "gate changed under the
		// decision" until the next spec resets the stub — past the empty-state
		// specs' 1 s Eventually timeout. Align the stub to the card's gate, post
		// the decision, and wait for the card to settle before returning so a
		// cleanup loop answering several stale permission cards in a row aligns
		// each one after the previous delivery advanced the gate.
		wrapper.alignPending(item.RequestID)
		// ⚠️ The operator arm: these fixtures are OperatorOnly, so the card's
		// Target is the operator and a lower arm is refused by the operator-tier
		// gate (the e2e cleanup plays the operator's answer).
		postIdempotentAnswer("api/1.0/attention/"+itemID+"/answer", map[string]any{
			"answered_by": "operator",
			"decision":    "deny",
		})
		Eventually(func() pkg.State { return getItem(itemID).State }, "5s").
			Should(Equal(pkg.AnsweredState))
		return
	}
	questions := item.Questions
	if len(questions) == 0 {
		postIdempotentAnswer("api/1.0/attention/"+itemID+"/answer", map[string]any{
			"answered_by": "e2e",
			"answer":      map[string]string{"kind": "text", "value": "e2e answer"},
		})
		return
	}
	answers := make([]map[string]string, 0, len(questions))
	for _, question := range questions {
		// A `text` answer carries `value` whatever the question's cardinality —
		// the operator's own words are one string either way — so it closes a
		// question of any kind without having to choose one of its options.
		answers = append(answers, map[string]string{
			"question": question.Tab,
			"kind":     "text",
			"value":    "e2e answer",
		})
	}
	postIdempotentAnswer("api/1.0/attention/"+itemID+"/answer", map[string]any{
		"answered_by": "e2e",
		"answers":     answers,
	})
}

// postIdempotentAnswer sends one answer and treats the store's ALREADY_ANSWERED
// refusal as success.
//
// ⚠️ The cleanup loops that call answer() run over every item the list returns,
// and a HELD permission card — open, answered_at set, delivery not yet observed —
// is still on that list while its verdict is already recorded. Re-answering it is
// refused 409 by design, and that refusal IS the end state a helper whose
// contract is "ensure this item is answered" is asking for. Treating it as a
// failure made the three empty-state cases red on their own cleanup loop rather
// than on the thing they assert.
func postIdempotentAnswer(path string, body any) {
	raw, err := json.Marshal(body)
	Expect(err).NotTo(HaveOccurred())
	resp, err := http.Post(
		baseURL+strings.TrimPrefix(path, "/"),
		"application/json",
		bytes.NewReader(raw),
	)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	content, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusConflict &&
		strings.Contains(string(content), "ALREADY_ANSWERED") {
		return
	}
	Expect(resp.StatusCode).To(BeNumerically(">=", 200), "POST %s: %s", path, string(content))
	Expect(resp.StatusCode).To(BeNumerically("<", 300), "POST %s: %s", path, string(content))
}

// answerAs answers a card through the API with an explicit User-Agent, so a case
// can assert that the board renders each card's OWN client rather than one shared
// value. The controller reads `user_agent` from the request itself and never from
// the body, so the header set here is what the store records.
func answerAs(itemID, userAgent string) {
	raw, err := json.Marshal(map[string]any{
		"answered_by": "e2e",
		"answer":      map[string]string{"kind": "text", "value": "e2e answer"},
	})
	Expect(err).NotTo(HaveOccurred())
	req, err := http.NewRequest(
		http.MethodPost,
		baseURL+"api/1.0/attention/"+itemID+"/answer",
		bytes.NewReader(raw),
	)
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	content, _ := io.ReadAll(resp.Body)
	Expect(resp.StatusCode).To(BeNumerically("<", 300), "answer failed: %s", string(content))
}

// getItem reads one item through the read API, decoding into pkg.Item so a case
// can assert the stored state and flag fields rather than the rendered DOM. The
// read API is the same one an arm uses, and it returns the item whatever its
// state.
func getItem(itemID string) pkg.Item {
	resp, err := http.Get(baseURL + "api/1.0/attention/" + itemID)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	content, _ := io.ReadAll(resp.Body)
	Expect(resp.StatusCode).To(Equal(http.StatusOK), "get failed: %s", string(content))
	var item pkg.Item
	Expect(json.Unmarshal(content, &item)).To(Succeed())
	return item
}

// deliveryStatus reads an item's delivery-trail status from the attempt route
// (GET /api/1.0/attention/<id>/attempt) — "did this answer reach the session?".
// A held card the arm has looked at and is still retrying reads `retrying`.
func deliveryStatus(itemID string) pkg.DeliveryStatus {
	resp, err := http.Get(baseURL + "api/1.0/attention/" + itemID + "/attempt")
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	content, _ := io.ReadAll(resp.Body)
	Expect(resp.StatusCode).To(Equal(http.StatusOK), "attempt read failed: %s", string(content))
	var report pkg.DeliveryReport
	Expect(json.Unmarshal(content, &report)).To(Succeed())
	return report.Status
}

// rowCount returns how many rows the board currently renders for an item. Zero
// means absent, one means present.
func rowCount(page playwright.Page, itemID string) int {
	count, err := page.Locator(fmt.Sprintf(rowSelectorFmt, itemID)).Count()
	Expect(err).NotTo(HaveOccurred())
	return count
}

// rowText returns a row's rendered text, so a case can assert on what the board
// draws INSIDE a row rather than on the row's presence alone.
//
// It returns "" instead of failing when the row is absent, because every caller
// polls it through Eventually: a spec failure inside a polling function aborts
// the wait on the first tick, which would turn "the row has not rendered yet"
// into a hard failure.
func rowText(page playwright.Page, itemID string) string {
	text, err := page.Locator(rowSelector(itemID)).TextContent()
	if err != nil {
		return ""
	}
	return text
}

// kindHiddenCount reads the number the kind switch says it is hiding. The span
// is rendered only when there is something to name, so absence is the zero
// state rather than a failure.
func kindHiddenCount(page playwright.Page) int {
	loc := page.Locator("[data-kind-hidden]")
	if count, err := loc.Count(); err != nil || count == 0 {
		return 0
	}
	text, err := loc.First().TextContent()
	Expect(err).NotTo(HaveOccurred())
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return 0
	}
	value, err := strconv.Atoi(fields[0])
	Expect(err).NotTo(HaveOccurred())
	return value
}

// openItemIDs returns the ids the store still counts as open, read through the
// list API an arm reads rather than through the board.
//
// The suite starts one binary against one datadir for the whole run, so items
// pushed by earlier specs are still in the store. A case that needs a board
// with nothing open therefore establishes that precondition itself instead of
// assuming a fresh store.
func openItemIDs() []string {
	resp, err := http.Get(baseURL + "api/1.0/attention")
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	content, _ := io.ReadAll(resp.Body)
	Expect(resp.StatusCode).To(Equal(http.StatusOK), "list failed: %s", string(content))
	var items []struct {
		ItemID string `json:"item_id"`
	}
	Expect(json.Unmarshal(content, &items)).To(Succeed())
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ItemID)
	}
	return ids
}

// renderedCount returns how many item rows the board renders, whichever items
// they belong to. Unlike rowCount it names no item, which is what makes it
// usable as the positive half of an assertion about a whole board.
func renderedCount(page playwright.Page) int {
	count, err := page.Locator("li.item").Count()
	Expect(err).NotTo(HaveOccurred())
	return count
}

// emptyStateCount returns how many empty-state statements the board renders.
// The statement is a rendering fact: the served markup carries it only when the
// server rendered no rows at all, and the client re-creates it only from
// collapseIfEmpty. So a count of zero on a board that also renders no rows is
// the blank region itself.
func emptyStateCount(page playwright.Page) int {
	count, err := page.Locator("p.empty").Count()
	Expect(err).NotTo(HaveOccurred())
	return count
}

// newPage opens a fresh page on the board. A page per spec keeps the parked-set
// and filter state from leaking between cases.
//
// ⚠️ It opts into the all-kinds view unless the caller names a kind itself.
// Every fixture these specs push is session-kind, and the board now defaults to
// manager-kind only, so the bare board renders no rows and every row assertion
// fails for a reason unrelated to the spec. The default view has its own
// coverage in the producer-kind suite; the kind link's own URL is what a spec
// passes when it wants that view here.
func newPage(path string) playwright.Page {
	if !strings.Contains(path, "producer_kind=") {
		if strings.Contains(path, "?") {
			path += "&producer_kind=all"
		} else {
			path += "?producer_kind=all"
		}
	}
	page, err := browser.NewPage()
	Expect(err).NotTo(HaveOccurred())
	_, err = page.Goto(baseURL+strings.TrimPrefix(path, "/"), playwright.PageGotoOptions{
		WaitUntil: playwright.WaitUntilStateLoad,
	})
	Expect(err).NotTo(HaveOccurred())
	return page
}

// rowSelector addresses one item's row, the form the existing cases build
// inline.
func rowSelector(itemID string) string {
	return fmt.Sprintf(rowSelectorFmt, itemID)
}

// staleVisible reports whether the board's not-tracking state is rendered.
//
// The span carries the hidden attribute in every response, so this is false on
// a board whose stream is healthy and true only once the stream's own onerror
// has shown it. It is a rendering fact read from the live DOM — the served
// markup is identical either way and cannot answer it.
func staleVisible(page playwright.Page) bool {
	visible, err := page.Locator(staleSelector).IsVisible()
	Expect(err).NotTo(HaveOccurred())
	return visible
}

// noteCount returns how many notes matching selector the board renders inside
// one item's row. Zero means the note is absent, one means it is rendered.
func noteCount(page playwright.Page, itemID, selector string) int {
	count, err := page.Locator(rowSelector(itemID) + " " + selector).Count()
	Expect(err).NotTo(HaveOccurred())
	return count
}

// failSpeak routes one item's read-aloud endpoint to a 500 for as long as the
// route stays registered, so a click that would otherwise succeed fails inside
// the browser and the page has to render its failure note.
//
// It is the precondition of the two note cases, never their assertion: both
// assert on what the DOM shows afterwards, and the second removes the route so
// the same action can succeed. The handler ignores Fulfill's error rather than
// asserting on it because it runs on playwright's dispatch goroutine, where a
// failed expectation would be reported against the wrong one — a route that
// never fulfilled shows up as the note never appearing.
func failSpeak(page playwright.Page) {
	Expect(page.Route(speakPattern, func(route playwright.Route) {
		status := http.StatusInternalServerError
		_ = route.Fulfill(playwright.RouteFulfillOptions{
			Status:      &status,
			ContentType: playwright.String("application/json"),
			Body:        `{"error":{"code":"INTERNAL","message":"e2e: speak forced to fail"}}`,
		})
	})).To(Succeed())
}

// clickSpeak presses one item's read-aloud control, so the page performs the
// action itself rather than the suite calling the endpoint directly.
func clickSpeak(page playwright.Page, itemID string) {
	Expect(page.Locator(rowSelector(itemID) + " " + speakSelector).Click()).To(Succeed())
}

// clickInfoToggle presses one item's info affordance, so the page performs the
// reveal itself rather than the suite setting the panel's hidden attribute.
func clickInfoToggle(page playwright.Page, itemID string) {
	Expect(page.Locator(rowSelector(itemID) + " " + infoToggleSelector).Click()).To(Succeed())
}

// infoPanelVisible reports whether one item's info panel is rendered. The
// panel ships hidden in every response, so this is a rendering fact read from
// the live DOM — the served markup is identical either way and cannot answer
// it.
func infoPanelVisible(page playwright.Page, itemID string) bool {
	visible, err := page.Locator(rowSelector(itemID) + " " + infoPanelSelector).IsVisible()
	Expect(err).NotTo(HaveOccurred())
	return visible
}

// computedStyle reads one CSS property off one element, as the browser
// resolves it. It is the only way to assert a control's slot: the served
// stylesheet states the rule, but only the browser can say what the element
// actually computes.
func computedStyle(page playwright.Page, selector, property string) string {
	value, err := page.Locator(selector).Evaluate(
		"el => getComputedStyle(el).getPropertyValue("+strconv.Quote(property)+")",
		nil,
	)
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(fmt.Sprintf("%v", value))
}

// textBox returns the bounding box of an element's TEXT, not of its border
// box. The two differ here and the difference is load-bearing: the card's text
// blocks reserve the corner band with a right margin, so the text ends where
// the reservation begins while the element's box stops at the same place — but
// a Range over the text is what the acceptance criterion names, and it is the
// only measurement that answers "does the text run through the controls".
func textBox(page playwright.Page, selector string) playwright.Rect {
	box, err := page.Locator(selector).Evaluate(`el => {
		const range = document.createRange();
		range.selectNodeContents(el);
		const r = range.getBoundingClientRect();
		return {x: r.x, y: r.y, width: r.width, height: r.height};
	}`, nil)
	Expect(err).NotTo(HaveOccurred())
	decoded, err := json.Marshal(box)
	Expect(err).NotTo(HaveOccurred())
	var rect playwright.Rect
	Expect(json.Unmarshal(decoded, &rect)).To(Succeed())
	return rect
}

// overlaps reports whether two rectangles share any area. Touching edges do
// not count: the reserved band is sized to clear the controls' leftmost edge,
// so a strict comparison is what distinguishes "wraps before the control" from
// "touches it".
func overlaps(a, b playwright.Rect) bool {
	return a.X < b.X+b.Width && b.X < a.X+a.Width && a.Y < b.Y+b.Height && b.Y < a.Y+a.Height
}

// infoExpanded reads one item's affordance state, the attribute the control
// reports to assistive technology.
func infoExpanded(page playwright.Page, itemID string) string {
	value, err := page.Locator(rowSelector(itemID) + " " + infoToggleSelector).
		GetAttribute("aria-expanded")
	Expect(err).NotTo(HaveOccurred())
	return value
}

// activeTab returns the question whose panel the board is currently showing.
//
// It reads the visible panel rather than the strip's own active class on
// purpose: the click handler sets the class and the panels in one pass, so a
// strip whose listener died with its node still carries "active" on the tab that
// was active when the node was replaced. Asserting on the class would therefore
// pass on exactly the wedged card this case exists to catch.
func activeTab(page playwright.Page, itemID string) string {
	value, err := page.Locator(rowSelector(itemID) + " .panel:not([hidden])").First().
		GetAttribute("data-question")
	Expect(err).NotTo(HaveOccurred())
	return value
}

// clickTab presses one tab on an item's card, so the page performs the switch
// rather than the suite setting the panel's hidden attribute directly.
func clickTab(page playwright.Page, itemID, tab string) {
	Expect(
		page.Locator(fmt.Sprintf("%s button[data-tab=%q]", rowSelector(itemID), tab)).Click(),
	).To(Succeed())
}

// binaryVCSRevision reads the commit the built binary carries in its OWN build
// info, via `go version -m` — the artifact's own stamp, never the checkout's
// HEAD. That distinction is the whole point of the footer: a repo read answers
// "which commit is the checkout at", which agrees with the binary only while the
// two are in step, and is the wrong answer exactly when they diverge.
//
// It returns "" when the binary carries no stamp, which is a real state rather
// than an error: a file-list build (`go build main.go`) suppresses Go's VCS
// stamping entirely, and the caller asserts on the emptiness rather than
// papering over it.
func binaryVCSRevision(binaryPath string) string {
	out, err := exec.Command("go", "version", "-m", binaryPath).Output()
	Expect(err).NotTo(HaveOccurred(), "go version -m failed on %s", binaryPath)
	for _, field := range strings.Fields(string(out)) {
		if value, found := strings.CutPrefix(field, "vcs.revision="); found {
			return value
		}
	}
	return ""
}

// --- cases -----------------------------------------------------------------

var _ = Describe("the attention board", func() {
	BeforeEach(func() {
		tts.reset()
	})

	It(
		"returns a parked answered card to the DOM when the Hide none level is clicked",
		func() {
			itemID := push("e2e: the switch case", "e2e-switch")
			answer(itemID)

			page := newPage("")
			defer func() { _ = page.Close() }()

			// The card is answered, so the default view parks it. Asserting the
			// click *handler* is the point: the switch itself is rendered
			// unconditionally by the server, so asserting its presence would pass
			// with every line of inline JS deleted.
			Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(0))

			Expect(page.Locator(hideNoneSelector).Click()).To(Succeed())

			Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(1))
		},
	)

	It(
		"rebuilds the kind link after the answered control rewrites the URL",
		func() {
			// ⚠️ The kind link's href is server-rendered from the load-time
			// request, while the answered switch rewrites the query with
			// replaceState. A link left holding the stale query silently resets
			// the other filter when it is followed — the mutual reset both the
			// Go comment and the CHANGELOG claim is prevented. Only a browser
			// can see this: the Go suite requests ?hide=none directly instead of
			// toggling into it, so it passes either way.
			itemID := push("e2e: the kind link case", "e2e-kind-link")
			answer(itemID)

			page := newPage("")
			defer func() { _ = page.Close() }()

			// Pick the Hide none level: the URL gains hide=none, and the kind
			// link must be rebuilt from it.
			Expect(page.Locator(hideNoneSelector).Click()).To(Succeed())
			Eventually(func() string { return page.URL() }).Should(ContainSubstring("hide=none"))

			// ⚠️ The assertion that actually catches the defect: FOLLOW the
			// link. Reading its href would pass on a link that is stale in the
			// same direction it was rendered, and the reset only shows up after
			// the navigation. newPage("") starts in the all-kinds view, so the
			// link on this page reads "Managers only" and must go there.
			Expect(page.Locator(`[data-board-kind]`).Click()).To(Succeed())
			Eventually(
				func() string { return page.URL() },
			).Should(ContainSubstring("producer_kind=manager"))
			Expect(page.URL()).To(ContainSubstring("hide=none"))
		},
	)

	It(
		"keeps the hide choice when the kind link is followed from the managers-only view",
		func() {
			// The other direction, and the one the review named second: from the
			// managers-only view, picking Hide none and then following
			// the link must land on the all-kinds view with the answered records
			// still showing, not silently re-hide them.
			itemID := push("e2e: the kind link back", "e2e-kind-link-back")
			answer(itemID)

			page := newPage("?producer_kind=manager")
			defer func() { _ = page.Close() }()

			Expect(page.Locator(hideNoneSelector).Click()).To(Succeed())
			Eventually(func() string { return page.URL() }).Should(ContainSubstring("hide=none"))

			Expect(page.Locator(`[data-board-kind]`).Click()).To(Succeed())
			Eventually(
				func() string { return page.URL() },
			).Should(ContainSubstring("producer_kind=all"))
			Expect(page.URL()).To(ContainSubstring("hide=none"))
		},
	)

	It(
		"keeps an agent-kind card pushed while the page is open off the managers-only view",
		func() {
			// ⚠️ The one half the Go suite cannot reach: the stream path's kind
			// filter is client-side JS, and the CHANGELOG claims a card pushed
			// while the board is open cannot leak onto a filtered view. Without
			// this spec that claim is untested, and the failure is silent — the
			// row simply appears.
			//
			// ⚠️ NOT a session-kind card. Since 97b2f49 "Show uncovered worker
			// cards in the default view" (2026-11-05) both the server filter and
			// this one keep a card whose Provenance.Uncovered is true, whatever
			// its kind: the manager-only view rests on a manager relaying the
			// worker's question, and an uncovered card has no manager to relay
			// it. Every session-kind card pushed here resolves uncovered,
			// because startBinary passes no -vault-dir: the task index is empty,
			// the session has no task, and workerUncovered answers true on that.
			// ⚠️ An EMPTY registry would answer the other way — covered — which
			// is why the fixture seeds its own; emptying sessionsDir to "match"
			// this comment would make the session card hidden and this spec pass
			// for the wrong reason. Agent, cron and dark-factory cards are never
			// asked the coverage question at all, so an agent-kind card is what
			// still exercises the filter on this path.
			page := newPage("?producer_kind=manager")
			defer func() { _ = page.Close() }()

			// Read before the push: the store carries cards from earlier specs, so
			// the count has a non-zero starting point and an absolute assertion
			// would encode the suite's ordering.
			// Wait for the board read first: the React page renders the list (or
			// the empty statement) and the count only once it has resolved.
			Eventually(func() (int, error) { return page.Locator("ul.items, p.empty").Count() }).
				Should(BeNumerically(">=", 1))
			hiddenBefore := kindHiddenCount(page)

			agentID := pushOfKind(
				"e2e: streamed agent card", "e2e-kind-stream-agent", pkg.AgentProducerKind,
			)
			Consistently(func() int { return rowCount(page, agentID) }).Should(Equal(0))
			// The count follows the stream. The server renders it once at load, so
			// without the script recomputing it a card that arrives later is
			// withheld by a board that does not say so — on the element that stops
			// a managers-only view reading as an empty queue.
			Eventually(func() int { return kindHiddenCount(page) }).
				Should(Equal(hiddenBefore + 1))

			// The positive control: the same stream, same page, a matching kind.
			// Without it this spec passes on a board whose stream is dead.
			managerID := pushOfKind(
				"e2e: streamed manager card", "e2e-kind-stream-manager", pkg.ManagerProducerKind,
			)
			Eventually(func() int { return rowCount(page, managerID) }).Should(Equal(1))
			// A matching card is not hidden, so the count must not move for it.
			Consistently(func() int { return kindHiddenCount(page) }).
				Should(Equal(hiddenBefore + 1))
		},
	)

	It("renders the open card and not the answered one on a fresh load", func() {
		openID := push("e2e: the open card", "e2e-default-open")
		answeredID := push("e2e: the answered card", "e2e-default-answered")
		answer(answeredID)

		page := newPage("")
		defer func() { _ = page.Close() }()

		Eventually(func() int { return rowCount(page, openID) }).Should(Equal(1))
		Consistently(func() int { return rowCount(page, answeredID) }).Should(Equal(0))
	})

	// The cleanup helper must speak the shape a question-bearing card requires:
	// one `answers` entry per question, each naming its own tab. A singular
	// `answer` for such a card is rejected 409 by the guard in
	// pkg/attention-item.go, so the helper reads the item first and posts the
	// per-question shape. This asserts the stored result directly, so it fails on
	// the unfixed helper whatever the spec order and whatever any other spec did —
	// unlike a criterion that only observes the empty-board specs, which pass
	// whenever the unrelated rating spec closes its card first.
	It(
		"answers a question-bearing card through the helper, one entry per question with distinct tabs",
		func() {
			itemID := pushQuestions(
				"e2e: the helper closes a two-question card",
				"e2e-answer-helper-questions",
			)

			answer(itemID)

			item := answeredItem(itemID)
			Expect(item.Answers).To(HaveLen(2))
			byQuestion := map[string]pkg.QuestionAnswer{}
			for _, answer := range item.Answers {
				byQuestion[answer.Question] = answer
			}
			Expect(byQuestion).To(HaveLen(2))
			Expect(byQuestion).To(HaveKey("Alpha"))
			Expect(byQuestion).To(HaveKey("Beta"))
			Expect(item.Answer).To(BeNil())
		},
	)

	// The board records that it painted a card, once per card: the first load
	// stamps displayed_at from the store's own clock, and a second load leaves
	// that instant identical because the store's first write wins. The card is
	// open on purpose — the default view parks answered cards, and this case is
	// about the ordinary painted card.
	It("records that the board painted a card, and a second load leaves it unchanged", func() {
		itemID := push("e2e: the seen card", "e2e-seen-card")

		page := newPage("")
		defer func() { _ = page.Close() }()

		Eventually(func() *libtime.DateTime { return getItem(itemID).DisplayedAt }).
			ShouldNot(BeNil())
		first := getItem(itemID).DisplayedAt.String()

		page2 := newPage("")
		defer func() { _ = page2.Close() }()

		Eventually(func() string {
			displayed := getItem(itemID).DisplayedAt
			if displayed == nil {
				return ""
			}
			return displayed.String()
		}).Should(Equal(first))
	})

	// ⚠️ The operator's report stated as the invariant it actually is: "if
	// everything is done ... we should show a something". A board that renders
	// neither a card nor the empty-state statement is the failure — the region
	// below the control row goes blank and certifies nothing.
	//
	// The store is shared across the suite, so the case makes its own
	// precondition: it answers every item the board still counts as open. What
	// is left are rows that exist only as dimmed records, which the default view
	// parks — the state the operator's board was in when they reported it.
	It(
		"says nothing needs the operator rather than rendering a blank region when every item is answered",
		func() {
			for _, itemID := range openItemIDs() {
				answer(itemID)
			}
			Eventually(openItemIDs).Should(BeEmpty())

			page := newPage("")
			defer func() { _ = page.Close() }()

			// The empty statement is what the default view owes once every record
			// is parked, and it is pinned by identity, count and text: exactly one
			// `p.empty`, zero item rows, and the sentence the zero-item path
			// renders. A board that rendered nothing at all cannot satisfy the
			// first of these, which is what the earlier `renderedCount + empty`
			// `> 0` probe could not tell apart from a blank region.
			Eventually(func() int { return emptyStateCount(page) }).
				WithTimeout(5 * time.Second).Should(Equal(1))
			Consistently(func() int { return renderedCount(page) }).Should(Equal(0))

			text, err := page.Locator("p.empty").TextContent()
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(text)).To(Equal("Nothing needs attention."))
		},
	)

	// ⚠️ The absence half, and the load-bearing one: a board that printed the
	// statement unconditionally would satisfy the all-answered case above and
	// only fail here. The store is shared, so the case makes its own
	// precondition — answer every open id — then pushes exactly one fresh card,
	// which the default view renders.
	//
	// The dedup key is named rather than left to choice: a collision with a key
	// another case already uses yields a suppressed or twinned row, which is a
	// failure for the wrong reason.
	//
	// ⚠️ The second paragraph closes the LIVE half, and it is the half no other
	// case in this suite observes. Every other case loads a fresh page *after*
	// the store changed, so a fix wired only into the load path would pass them
	// all while the live board — the surface the operator actually reported —
	// stayed blank. The frame is an upsert, not a remove: the stream reads
	// ReadBoard (pkg/handler/attention-stream.go), so an answered item stays in
	// the rendered map with changed HTML and is sent as an upsert carrying the
	// dimmed row. The client parks it and renders the statement.
	It(
		"does not claim nothing needs the operator while an open card is rendered",
		func() {
			for _, itemID := range openItemIDs() {
				answer(itemID)
			}
			Eventually(openItemIDs).Should(BeEmpty())

			openID := push("e2e: the open card", "e2e-absence-guard")

			page := newPage("")
			defer func() { _ = page.Close() }()

			// The leading positive is load-bearing: without it the absence below
			// would also be satisfied by a card that never rendered at all.
			Eventually(func() int { return rowCount(page, openID) }).Should(Equal(1))
			// Exactly one row, because every other record was answered and the
			// default view parks answered records.
			Consistently(func() int { return renderedCount(page) }).Should(Equal(1))
			// The statement is absent while an open card stands. The explicit
			// WithTimeout is deliberate: Consistently's default window is 100 ms,
			// which is too short to mean anything on a browser absence assertion.
			Consistently(func() int { return emptyStateCount(page) }).
				WithTimeout(5 * time.Second).Should(Equal(0))

			// The live half: answering the last open card on an already-open
			// board must render the statement without a reload.
			answer(openID)
			Eventually(func() int { return emptyStateCount(page) }).
				WithTimeout(5 * time.Second).Should(Equal(1))
			Consistently(func() int { return renderedCount(page) }).
				WithTimeout(5 * time.Second).Should(Equal(0))
		},
	)

	// ⚠️ The toggle round-trip, and the guard for the frozen constraint: an
	// implementation that discharged the parked set to reach the empty state
	// would satisfy the all-answered case and fail here, because the record
	// could no longer be restored. The store is shared, so the case establishes
	// its own all-answered precondition, then pushes and answers one fresh card
	// so the toggle has exactly one parked record to restore.
	It(
		"replaces the empty statement with the parked record when the Hide none level is clicked",
		func() {
			for _, itemID := range openItemIDs() {
				answer(itemID)
			}
			Eventually(openItemIDs).Should(BeEmpty())

			itemID := push("e2e: the toggle round-trip", "e2e-toggle-roundtrip")
			answer(itemID)
			Eventually(openItemIDs).Should(BeEmpty())

			page := newPage("")
			defer func() { _ = page.Close() }()

			// The answered card is parked, not rendered, and the statement stands
			// in its place.
			Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(0))
			Eventually(func() int { return emptyStateCount(page) }).
				WithTimeout(5 * time.Second).Should(Equal(1))

			Expect(page.Locator(hideNoneSelector).Click()).To(Succeed())

			// The record returns and the statement is gone.
			Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(1))
			Eventually(func() int { return emptyStateCount(page) }).Should(Equal(0))
		},
	)

	// ⚠️ The cleanup-helper contract for a permission card. The empty-state
	// cases above answer every open item through answer(), and the store is
	// shared, so a permission card an earlier spec left open reaches it. A text
	// answer on a permission card is accepted by the store but never delivered
	// ("the card carries no permission verdict (decision )"), leaving the card
	// HELD and open forever — the 1 s Eventually(openItemIDs).Should(BeEmpty())
	// timeout that failed v0.160.0–v0.161.0. The helper must send a decision so
	// the card settles and leaves the open list.
	It("answers a permission card with a decision so the delivery arm settles it", func() {
		itemID := pushPermission(
			"e2e: the cleanup helper answers a permission card",
			"e2e-answer-permission-card",
		)

		answer(itemID)

		Eventually(func() pkg.State { return getItem(itemID).State }, "5s").
			Should(Equal(pkg.AnsweredState))
		Expect(getItem(itemID).Decision).To(Equal(pkg.DenyDecision))
		Eventually(openItemIDs).ShouldNot(ContainElement(itemID))
	})

	// ⚠️ Two permission cards naming the SAME gate — what two specs each pushing
	// their first permission card produce (permGateSeq resets per spec, so both
	// carry req-<session>-1). The cleanup loop answers both in one spec: the
	// first delivery advances the stub's pending question to -2, so the second
	// card's gate no longer matches and the delivery arm retries "gate changed
	// under the decision" until the next spec resets the stub — past the
	// empty-state Eventually's 1 s timeout (v0.163.2 run 49748711246).
	It(
		"settles a second permission card the cleanup loop answers after an earlier one advanced the stub gate",
		func() {
			gate := nextPermGate(e2eSessionID)
			first := pushCardFor(e2eSessionID, pkg.PushRequest{
				DedupKey:        "e2e-cleanup-perm-1",
				Payload:         "e2e: the first cleanup permission card",
				InterruptClass:  pkg.InterruptClass("approve"),
				AnswerMechanism: pkg.PermissionAnswerMechanism,
				RequestID:       gate,
			})
			second := pushCardFor(e2eSessionID, pkg.PushRequest{
				DedupKey:        "e2e-cleanup-perm-2",
				Payload:         "e2e: the second cleanup permission card",
				InterruptClass:  pkg.InterruptClass("approve"),
				AnswerMechanism: pkg.PermissionAnswerMechanism,
				RequestID:       gate,
			})

			answer(first)
			answer(second)

			Eventually(func() pkg.State { return getItem(first).State }, "5s").
				Should(Equal(pkg.AnsweredState))
			Eventually(func() pkg.State { return getItem(second).State }, "5s").
				Should(Equal(pkg.AnsweredState))
		},
	)

	It("renders the answered card too when the view is hide=none", func() {
		openID := push("e2e: the open card", "e2e-none-open")
		answeredID := push("e2e: the answered card", "e2e-none-answered")
		answer(answeredID)

		page := newPage("?hide=none")
		defer func() { _ = page.Close() }()

		Eventually(func() int { return rowCount(page, openID) }).Should(Equal(1))
		Eventually(func() int { return rowCount(page, answeredID) }).Should(Equal(1))
	})

	// The dimmed record names the CLIENT that answered, not only the surface —
	// which is the entire point of the field, because a board click and a local
	// script both arrive on loopback and both stamp the same `answered_by`.
	//
	// ⚠️ Two cards with two user agents, each asserted against its OWN: a single
	// card passes on a board that renders one shared client for every record,
	// which is the bug this case exists to catch. Fixture store only — driving a
	// browser against the live board would record an answer nobody gave.
	It("renders each answered card's own recorded client beside its answer", func() {
		browserID := push("e2e: answered from a browser", "e2e-client-browser")
		answerAs(browserID, "Mozilla/5.0 (Macintosh; rv:141.0) Firefox/141.0")
		scriptID := push("e2e: answered from a script", "e2e-client-script")
		answerAs(scriptID, "curl/8.7.1")

		page := newPage("?hide=none")
		defer func() { _ = page.Close() }()

		Eventually(func() string { return rowText(page, browserID) }).
			WithTimeout(5 * time.Second).
			Should(ContainSubstring("client: Mozilla/5.0 (Macintosh; rv:141.0) Firefox/141.0 @ 127.0.0.1:"))
		Eventually(func() string { return rowText(page, scriptID) }).
			WithTimeout(5 * time.Second).
			Should(ContainSubstring("client: curl/8.7.1 @ 127.0.0.1:"))

		// Distinct, not merely present: each record carries its own client.
		Expect(rowText(page, browserID)).NotTo(ContainSubstring("curl/8.7.1"))
		Expect(rowText(page, scriptID)).NotTo(ContainSubstring("Firefox"))
	})

	// ⚠️ The footer's identity is asserted against the BINARY'S OWN stamp, never
	// against the checkout — which makes this case the regression guard for the
	// deploy recipe as well. The suite builds with `go build -o out .`, the
	// package form; a binary built as a file list (`go build main.go`) carries no
	// vcs.revision, so the footer renders its explicit "No build identity" line
	// and this case reddens, instead of the board shipping unable to say which
	// build it is. The expected value is read from the artifact itself, so a page
	// that resolved the sha from the repo at render time cannot satisfy it.
	//
	// The abbreviation's exact width is asserted in the handler specs; what this
	// case adds is that the value reaching the footer is the artifact's own.
	It("renders the running binary's own commit in the footer", func() {
		revision := binaryVCSRevision(binPath)
		Expect(revision).NotTo(BeEmpty(), "the suite's own build carries no VCS stamp")

		page := newPage("")
		defer func() { _ = page.Close() }()

		// The footer is server-rendered with the document, so it is present once
		// the load event has fired and needs no Eventually to wait for it.
		text, err := page.Locator("footer.build-identity").TextContent()
		Expect(err).NotTo(HaveOccurred())

		// Shortened the way buildidentity shortens it — only when it is longer —
		// so a revision already shorter than the display width is compared whole
		// rather than sliced past its end.
		short := revision
		if len(short) > 12 {
			short = short[:12]
		}
		Expect(text).To(ContainSubstring(short))
		Expect(text).To(ContainSubstring("committed"))
		Expect(text).NotTo(ContainSubstring("No build identity"))
	})

	// ⚠️ The operator's report, end to end in a real browser: answer one card and
	// the producer's next push of the SAME dedup_key writes a new row, which used
	// to render as a fresh prompt — one ask, two answers.
	//
	// The precondition assertion is load-bearing and is NOT decoration: the store's
	// suppression is open-scoped, so a second row is what the store is supposed to
	// write here. If it ever stops writing one, this case must fail loudly rather
	// than pass because there is no twin left to suppress — the rule that owns that
	// behaviour is Attention Item Schema's and is a separate change.
	It("does not offer a re-pushed ask as a prompt when its sibling is answered", func() {
		answeredID := push("e2e: the re-pushed ask", "e2e-repush")
		answer(answeredID)

		repushedID := push("e2e: the re-pushed ask", "e2e-repush")
		Expect(repushedID).NotTo(Equal(answeredID))

		// ?hide=none so the answered record is not parked by the filter — the
		// assertion below is then about the row being withheld, not about a filter
		// removing it. The leading positive is what keeps the absence meaningful:
		// without it, a board that rendered nothing at all would also pass.
		page := newPage("?hide=none")
		defer func() { _ = page.Close() }()

		Eventually(func() int { return rowCount(page, answeredID) }).Should(Equal(1))
		Consistently(func() int { return rowCount(page, repushedID) }).Should(Equal(0))
	})

	It("removes a row from the DOM when the item is answered over the SSE stream", func() {
		itemID := push("e2e: the streamed answer", "e2e-sse")

		// The default view, not ?hide=none: the row must be one the filter parks
		// once it is answered, or the absence below could never happen. The
		// answer goes through the API rather than the page's own form, so the
		// page can only learn of it over the stream — which is what makes this a
		// test of the stream rather than of a local click handler.
		page := newPage("")
		defer func() { _ = page.Close() }()

		// The leading positive is load-bearing: without it the absence below
		// would also be satisfied by a card that never rendered at all.
		Eventually(func() int { return rowCount(page, itemID) }).
			WithTimeout(5 * time.Second).Should(Equal(1))

		answer(itemID)

		Eventually(func() int { return rowCount(page, itemID) }).
			WithTimeout(5 * time.Second).Should(Equal(0))
	})

	It("forwards the utterance to the tts server when the read-aloud control is clicked", func() {
		itemID := push("e2e: read this aloud", "e2e-speak")

		page := newPage("")
		defer func() { _ = page.Close() }()

		// Click the control inside the seeded row, so the assertion is about
		// this item's utterance rather than any row's.
		rowSpeak := page.Locator(
			fmt.Sprintf("%s %s", fmt.Sprintf(rowSelectorFmt, itemID), speakSelector),
		)
		// Eventually: the React page renders its rows after the board read, not at load.
		Eventually(rowSpeak.Count).Should(Equal(1))
		Expect(rowSpeak.Click()).To(Succeed())

		Eventually(tts.utterances).Should(ContainElement("e2e: read this aloud"))
	})

	// Protects: one garbage stream frame neither crashes the page nor kills the
	// board's live updates — the frame after it still drives an update, and a
	// later real change still renders.
	//
	// ⚠️ The vanilla page parsed each frame's `html` and swapped it into the
	// row, so this case used to serve a well-formed frame carrying an `<li>`
	// fragment and look for that fragment. The React board reads no frame
	// content: every event is a trigger to re-read GET /board. So the frames are
	// served by a route (the store has no path that emits a malformed one), and
	// the evidence is user-visible instead: a card the page can learn of ONLY
	// through those routed frames renders, nothing throws, and after the route is
	// lifted a real change pushed through the API renders too. The name is kept
	// because scenarios/001-board-browser-cases.md cites it verbatim; React logs
	// nothing for the frame, so no console line is asserted.
	It("logs a malformed stream frame and still applies the frame that follows it", func() {
		malformed := `{"type":"upsert","item_id":"e2e-truncated`
		wellFormed, err := json.Marshal(map[string]string{
			"type":    "upsert",
			"item_id": "e2e-frame-survivor",
		})
		Expect(err).NotTo(HaveOccurred())

		var mu sync.Mutex
		var thrown []error

		page := newPage("")
		defer func() { _ = page.Close() }()

		page.OnPageError(func(err error) {
			mu.Lock()
			defer mu.Unlock()
			thrown = append(thrown, err)
		})
		var realStreams int64
		page.OnResponse(func(response playwright.Response) {
			if strings.HasSuffix(response.URL(), "/api/1.0/attention/stream") &&
				strings.HasPrefix(response.Headers()["content-type"], "text/event-stream") &&
				response.Headers()["x-e2e-routed"] == "" {
				atomic.AddInt64(&realStreams, 1)
			}
		})
		// Registered before the navigation that opens the channel: newPage has
		// already loaded once, so the reload is what puts this page's stream
		// behind the route. `retry` keeps EventSource's reconnect after each
		// served body short, so the routed frames repeat while the route stands.
		Expect(page.Route(streamPattern, func(route playwright.Route) {
			_ = route.Fulfill(playwright.RouteFulfillOptions{
				ContentType: playwright.String("text/event-stream"),
				Headers:     map[string]string{"x-e2e-routed": "1"},
				Body: "retry: 250\n\ndata: " + malformed + "\n\ndata: " +
					string(wellFormed) + "\n\n",
			})
		})).To(Succeed())
		_, err = page.Reload(
			playwright.PageReloadOptions{WaitUntil: playwright.WaitUntilStateLoad},
		)
		Expect(err).NotTo(HaveOccurred())

		// Pushed after the reload, while the real stream is unreachable: the page
		// can only learn of this card through the routed frames, so its row is
		// proof the frames around the malformed one drove an update.
		routedID := push("e2e: learned through the routed frames", "e2e-frame-routed")
		Eventually(func() int { return rowCount(page, routedID) }).
			WithTimeout(10 * time.Second).Should(Equal(1))

		// Lift the route and wait for a real stream to attach: the store
		// baselines a client before its headers go out, so a change pushed after
		// that response is guaranteed to reach it.
		Expect(page.Unroute(streamPattern)).To(Succeed())
		Eventually(func() int64 { return atomic.LoadInt64(&realStreams) }).
			WithTimeout(10 * time.Second).Should(BeNumerically(">=", 1))

		laterID := push("e2e: the real update after the garbage", "e2e-frame-later")
		Eventually(func() int { return rowCount(page, laterID) }).
			WithTimeout(10 * time.Second).Should(Equal(1))

		// The board itself never fell into its error state.
		errCount, err := page.Locator("p.err").Count()
		Expect(err).NotTo(HaveOccurred())
		Expect(errCount).To(Equal(0))

		mu.Lock()
		defer mu.Unlock()
		// Caught, not thrown: the page's own window.onerror never saw it.
		Expect(thrown).To(BeEmpty())
	})

	It("shows the not-tracking state when the stream dies and clears it when it returns", func() {
		page := newPage("")
		defer func() { _ = page.Close() }()

		// Abort, not an error status. EventSource re-establishes the connection
		// after a network error but fails it for good on a non-200 response or a
		// wrong content type — so a route fulfilling 500 would prove the first
		// half of this case and make the second half impossible.
		Expect(page.Route(streamPattern, func(route playwright.Route) {
			_ = route.Abort()
		})).To(Succeed())
		_, err := page.Reload(
			playwright.PageReloadOptions{WaitUntil: playwright.WaitUntilStateLoad},
		)
		Expect(err).NotTo(HaveOccurred())

		// The board's own onerror unhides it. Read from the rendered page rather
		// than from the served markup: the span ships hidden in every response,
		// so the source cannot tell a dead stream from a healthy one.
		Eventually(func() bool { return staleVisible(page) }).
			WithTimeout(10 * time.Second).Should(BeTrue())

		// Letting the request through is what restores the stream. Nothing here
		// re-opens it — EventSource reconnects on its own. The state clears on
		// the reconnect's open and on any later frame; each attempt still makes a
		// real change so a frame is there to carry it either way.
		Expect(page.Unroute(streamPattern)).To(Succeed())

		attempt := 0
		Eventually(func() bool {
			attempt++
			push(fmt.Sprintf("e2e: recovery %d", attempt), fmt.Sprintf("e2e-recover-%d", attempt))
			return !staleVisible(page)
		}).WithTimeout(45 * time.Second).WithPolling(500 * time.Millisecond).Should(BeTrue())

		// And it stays cleared, so the recovery is not a single repaint.
		Consistently(func() bool { return staleVisible(page) }).
			WithTimeout(2 * time.Second).Should(BeFalse())
	})

	It("recovers when the stream returns a response that is not an event stream", func() {
		page := newPage("")
		defer func() { _ = page.Close() }()

		// ⚠️ The complement of the abort case above, and the reason it cannot be
		// folded into it. EventSource re-establishes a network error but fails the
		// connection for GOOD on a non-200 status or a body whose content type is
		// not text/event-stream: readyState goes CLOSED and no retry is scheduled.
		// The server produces exactly that shape when the baseline render fails —
		// ServeHTTP returns before it sets the header — so this is the case the
		// board's own reconnect exists for, and the one a restart cannot exercise
		// (a restart is a network drop, which recovers on its own).
		var requests int64
		Expect(page.Route(streamPattern, func(route playwright.Route) {
			atomic.AddInt64(&requests, 1)
			_ = route.Fulfill(playwright.RouteFulfillOptions{
				Status:      playwright.Int(200),
				ContentType: playwright.String("text/plain; charset=utf-8"),
				Body:        playwright.String(""),
			})
		})).To(Succeed())
		_, err := page.Reload(
			playwright.PageReloadOptions{WaitUntil: playwright.WaitUntilStateLoad},
		)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() bool { return staleVisible(page) }).
			WithTimeout(10 * time.Second).Should(BeTrue())

		// The page must ask again. EventSource will not, so a count that stays at
		// one is precisely the defect this case exists to catch — and it is the
		// assertion the abort case above can never make, because there the retry
		// is EventSource's own.
		Eventually(func() int64 { return atomic.LoadInt64(&requests) }).
			WithTimeout(20 * time.Second).Should(BeNumerically(">", 1))

		// Letting the request through is what restores the stream. Nothing here
		// re-opens it: the reconnect is the page's own.
		Expect(page.Unroute(streamPattern)).To(Succeed())

		attempt := 0
		Eventually(func() bool {
			attempt++
			push(
				fmt.Sprintf("e2e: terminal recovery %d", attempt),
				fmt.Sprintf("e2e-terminal-recover-%d", attempt),
			)
			return !staleVisible(page)
		}).WithTimeout(45 * time.Second).WithPolling(500 * time.Millisecond).Should(BeTrue())

		// And it stays cleared, so the recovery is not a single repaint.
		Consistently(func() bool { return staleVisible(page) }).
			WithTimeout(2 * time.Second).Should(BeFalse())
	})

	It("keeps a failure note when a stream event replaces its row, so the note survives", func() {
		itemID := push("e2e: the note that must survive", "e2e-note-survives")

		// hide=none, so answering the item replaces its row in place with the
		// dimmed record instead of removing it. A row swap is what destroys a
		// note, and a removed row would let the assertion below pass for a
		// reason unrelated to what it claims.
		page := newPage("?hide=none")
		defer func() { _ = page.Close() }()

		Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(1))

		failSpeak(page)
		clickSpeak(page, itemID)

		Eventually(func() int { return noteCount(page, itemID, failedNoteSelector) }).
			WithTimeout(5 * time.Second).Should(Equal(1))

		// The answer goes through the API rather than through the page, so the
		// page can only learn of it over the stream — the technique the existing
		// stream case uses, and what makes this a test of the stream rather than
		// of a local click handler.
		answer(itemID)

		// The row really was replaced: it is the dimmed record now.
		Eventually(func() int { return noteCount(page, itemID, ".record") }).
			WithTimeout(5 * time.Second).Should(Equal(1))

		// And the note that swap would have destroyed is still rendered.
		Consistently(func() int { return noteCount(page, itemID, failedNoteSelector) }).
			WithTimeout(2 * time.Second).Should(Equal(1))
	})

	It(
		"applies a frame atomically, so a throw inside the update never leaves a half-updated row",
		func() {
			// Protects: a fault inside a stream-driven update never leaves the card
			// half-applied — the row is either untouched or fully updated, the
			// per-card state the operator can see (here a failure note) survives,
			// and the next real update still renders.
			//
			// ⚠️ The vanilla probe patched querySelector('form.answer') to throw
			// inside upsertRow's DOM swap and read a console line naming the
			// frame. React has neither: it swaps no DOM and logs nothing. Its
			// update path is "stream event → GET /board → setItems", so the fault
			// is injected there instead: the first board re-read after the
			// re-push is served a truncated JSON body (a half-written update).
			// That is the same class of fault — the update's input is unusable
			// part-way through — and it reaches the browser deterministically.
			itemID := push("e2e: the row that must not half-update", "e2e-atomic-update")

			page := newPage("")
			defer func() { _ = page.Close() }()

			Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(1))

			// A failure note is what gives the update something to lose, put there
			// by failing the read-aloud POST — the technique the two note cases
			// above already use. It is card-local state the server never sends,
			// so only a card that survived the update keeps it.
			failSpeak(page)
			clickSpeak(page, itemID)
			Eventually(func() int { return noteCount(page, itemID, failedNoteSelector) }).
				WithTimeout(5 * time.Second).Should(Equal(1))

			// One-shot fault: the next board read is cut off mid-array, every read
			// after it passes through. The counter is what proves the fault was
			// actually served, so the assertions below cannot pass on an update
			// that never ran.
			var faulted int64
			Expect(page.Route("**/api/1.0/attention/board", func(route playwright.Route) {
				if atomic.CompareAndSwapInt64(&faulted, 0, 1) {
					_ = route.Fulfill(playwright.RouteFulfillOptions{
						ContentType: playwright.String("application/json"),
						Body:        `[{"item_id":"` + itemID + `","payload":"e2e: half`,
					})
					return
				}
				_ = route.Continue()
			})).To(Succeed())

			// A differing payload on the same dedup key updates the item in place,
			// so the store's render changes, the stream sends an event and the page
			// runs its update path. A byte-identical re-push renders identically and
			// the stream sends nothing.
			repushedID := push(
				"e2e: the row that must not half-update, re-rendered",
				"e2e-atomic-update",
			)
			Expect(repushedID).To(Equal(itemID), "the re-push must update in place, not add a row")
			Eventually(func() int64 { return atomic.LoadInt64(&faulted) }).
				WithTimeout(10*time.Second).Should(Equal(int64(1)),
				"the stream event never drove a board re-read, so the fault never landed")

			// Atomicity. Untouched and fully applied both keep the row and its
			// note; only a half-applied (or torn-down) board loses them.
			Consistently(func() int { return noteCount(page, itemID, failedNoteSelector) }).
				WithTimeout(2*time.Second).Should(Equal(1),
				"the row lost its note, so the faulty update was applied part-way")

			// And the stream still drives updates: the next real change renders in
			// full, on the same card, with the note still in place.
			push("e2e: the row that must not half-update, applied after", "e2e-atomic-update")
			Eventually(func() string { return rowText(page, itemID) }).
				WithTimeout(10 * time.Second).Should(ContainSubstring("applied after"))
			Expect(noteCount(page, itemID, failedNoteSelector)).To(Equal(1))
		},
	)

	It(
		"keeps a control working when a stream event replaces its row, so a re-rendered card still answers",
		func() {
			// Protects: after a stream update re-renders a card, its controls
			// still work and the operator's chosen tab is kept — the tab strip
			// and the Dismiss button both, the two controls that once went inert
			// on a re-rendered row (measured 2026-09-28, vanilla page).
			//
			// ⚠️ The vanilla page swapped the row node, so this case marked the
			// old node and waited for the mark to vanish. React swaps in no
			// server HTML, so node identity says nothing about whether the
			// update landed; the landed-update
			// signal is now the re-pushed payload text rendering in the row.
			itemID := pushQuestions(
				"e2e: the control that must survive a swap",
				"e2e-control-survives",
			)

			page := newPage("")
			defer func() { _ = page.Close() }()

			Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(1))

			// Before the swap the strip answers, so a failure below is about the
			// swap and not about a strip that never worked.
			Expect(activeTab(page, itemID)).To(Equal("Alpha"))
			clickTab(page, itemID, "Beta")
			Expect(activeTab(page, itemID)).To(Equal("Beta"))

			// Re-push the same producer and dedup key: the store updates the
			// item in place, the stream sends an event, and the page re-reads
			// the board and re-renders the card. The payload differs because a
			// byte-identical re-push renders identically and the stream sends
			// nothing — no update would happen.
			repushedID := pushQuestions(
				"e2e: the control that must survive a swap, re-rendered",
				"e2e-control-survives",
			)
			Expect(repushedID).To(Equal(itemID), "the re-push must update in place, not add a row")

			// The update really landed: the new payload is on screen. Waiting for
			// it is what makes the clicks below about the re-rendered card rather
			// than the pre-update one. The operator's chosen tab is still the one
			// shown, so the update did not reset the strip to the first question.
			Eventually(func() string { return rowText(page, itemID) }).
				WithTimeout(10 * time.Second).Should(ContainSubstring("re-rendered"))
			settle(func(g Gomega) {
				g.Expect(activeTab(page, itemID)).To(Equal("Beta"))
			})

			// The control still works on the node the stream put there.
			clickTab(page, itemID, "Alpha")
			Expect(activeTab(page, itemID)).To(Equal("Alpha"))

			// And the second binding style on the same row still works: Dismiss
			// is a submit, so this is the form handler rather than the strip.
			Expect(page.Locator(rowSelector(itemID) + " button[value=skip]").Click()).To(Succeed())
			Eventually(func() int { return rowCount(page, itemID) }).
				WithTimeout(5 * time.Second).Should(Equal(0))
		},
	)

	It("clears the note when the retry succeeds, so no stale failure outlives its cause", func() {
		itemID := push("e2e: the note that must clear", "e2e-note-clears")

		// hide=none for the same reason as the case above: the row has to
		// survive the answer below, or its absence would answer this for us.
		page := newPage("?hide=none")
		defer func() { _ = page.Close() }()

		Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(1))

		failSpeak(page)
		clickSpeak(page, itemID)

		Eventually(func() int { return noteCount(page, itemID, failedNoteSelector) }).
			WithTimeout(5 * time.Second).Should(Equal(1))

		// The route is removed, so the retry reaches the board and succeeds.
		Expect(page.Unroute(speakPattern)).To(Succeed())
		clickSpeak(page, itemID)

		// The note is cleared rather than merely moved: the success replaces it
		// in the same card.
		Eventually(func() int { return noteCount(page, itemID, failedNoteSelector) }).
			WithTimeout(5 * time.Second).Should(Equal(0))

		// And it stays cleared across the row swap the answer below causes. A
		// stale failure must not outlive its cause: had the page kept the
		// failure it was shown, the swap would have re-rendered it here.
		answer(itemID)
		Eventually(func() int { return noteCount(page, itemID, ".record") }).
			WithTimeout(5 * time.Second).Should(Equal(1))
		Consistently(func() int { return noteCount(page, itemID, failedNoteSelector) }).
			WithTimeout(2 * time.Second).Should(Equal(0))
	})

	// ⚠️ The suite's package total is asserted in BOTH scenario files, not only
	// scenario 001: `scenarios/002-board-answer-shapes.md` carries the same hard
	// `N of N Specs` line, and it is the package total rather than that file's
	// own case count, so these two board cases move it too. The spec named only
	// scenario 001, so the second edit is a finding rather than an instruction it
	// anticipated — leaving it stale would turn the board's pre-release gate into
	// a check that fails on a correct build.
	//
	// ⚠️ The same finding holds for the two corner-band and navigation cases
	// added below: they move the package total again (25 → 27), so BOTH scenario
	// files move with them. Recorded here beside the previous instance of the
	// finding rather than only in the changelog, because the next case added to
	// this file will hit it a third time.
	//
	// ⚠️ The card's info affordance is driven here in a real browser because the
	// panel ships hidden in EVERY response: the served markup is identical
	// whether a card is open or closed, so only the browser's rendered state can
	// tell the two apart. The served-HTML criteria are a sibling prompt's.
	It("reveals a card's metadata from the info affordance and reports its state", func() {
		itemID := push("e2e: the card that reveals its metadata", "e2e-info-reveal")

		page := newPage("")
		defer func() { _ = page.Close() }()

		// The leading positive, so every absence below is a withheld thing rather
		// than a dropped row.
		Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(1))

		// Exactly one affordance and one panel on this row. The count is scoped to
		// the row because the fixture store is shared across the whole run and a
		// page-wide count could be satisfied by another case's row.
		toggleCount, err := page.Locator(rowSelector(itemID) + " " + infoToggleSelector).Count()
		Expect(err).NotTo(HaveOccurred())
		Expect(toggleCount).To(Equal(1))
		panelCount, err := page.Locator(rowSelector(itemID) + " " + infoPanelSelector).Count()
		Expect(err).NotTo(HaveOccurred())
		Expect(panelCount).To(Equal(1))

		// A visible glyph and an accessible name, and BOTH halves are required.
		// v0.18.0 rejected an icon-only read-aloud control on this board because
		// the control's meaning lived in a hover-only `title` plus an `aria-label`
		// only assistive tech sees. The visible `i` is the meaning here; the
		// `aria-label` is the accessible name.
		glyph, err := page.Locator(rowSelector(itemID) + " " + infoToggleSelector).TextContent()
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(glyph)).To(Equal("i"))
		label, err := page.Locator(rowSelector(itemID) + " " + infoToggleSelector).
			GetAttribute("aria-label")
		Expect(err).NotTo(HaveOccurred())
		Expect(label).NotTo(BeEmpty())

		// The one placement assertion: the affordance sits at the row's top right.
		Expect(page.Locator(rowSelector(itemID)).ScrollIntoViewIfNeeded()).To(Succeed())
		rowBox, err := page.Locator(rowSelector(itemID)).BoundingBox()
		Expect(err).NotTo(HaveOccurred())
		toggleBox, err := page.Locator(rowSelector(itemID) + " " + infoToggleSelector).BoundingBox()
		Expect(err).NotTo(HaveOccurred())
		Expect(rowBox).NotTo(BeNil())
		Expect(toggleBox).NotTo(BeNil())
		Expect(toggleBox.X).To(BeNumerically(">", rowBox.X+rowBox.Width/2))
		Expect(toggleBox.Y).To(BeNumerically("<", rowBox.Y+40))

		// Closed first: the panel ships hidden and the control reports so.
		Expect(infoPanelVisible(page, itemID)).To(BeFalse())
		Expect(infoExpanded(page, itemID)).To(Equal("false"))

		// A real click reveals it. ⚠️ No Reload is issued anywhere after this
		// click — "without a page reload" is the criterion, so the reveal must
		// come from the page's own handler.
		clickInfoToggle(page, itemID)
		Eventually(func() bool { return infoPanelVisible(page, itemID) }).
			WithTimeout(5 * time.Second).Should(BeTrue())
		Eventually(func() string { return infoExpanded(page, itemID) }).Should(Equal("true"))

		// The revealed text is the card's own metadata. The producer line and the
		// `state - createdAt` footer both live inside the panel, so this is the
		// observable form of "the reveal changes the row's metadata from absent to
		// present".
		panelText, err := page.Locator(rowSelector(itemID) + " " + infoPanelSelector).TextContent()
		Expect(err).NotTo(HaveOccurred())
		Expect(panelText).To(ContainSubstring(e2eProducerID))

		// A two-way toggle, not a one-way control — the defect this half exists to
		// catch.
		clickInfoToggle(page, itemID)
		Eventually(func() bool { return infoPanelVisible(page, itemID) }).Should(BeFalse())
		Eventually(func() string { return infoExpanded(page, itemID) }).Should(Equal("false"))
	})

	// Protects: an update arriving over the stream leaves the card's info
	// affordance operable, and the operator's open panel is not silently lost.
	//
	// ⚠️ The vanilla page replaced the row with server markup that ships the
	// panel hidden, so it came back CLOSED by construction and this case
	// asserted closed. React keeps the operator's per-card UI state across the
	// update, so the panel stays OPEN — the
	// acceptance criterion allows either ("still showing its metadata, or
	// closed with the affordance still operable"). The case asserts the React
	// outcome, then drives the toggle both ways on the updated card.
	It("keeps the info affordance working when a stream event replaces its row", func() {
		itemID := push("e2e: the card that survives a swap", "e2e-info-survives")

		page := newPage("")
		defer func() { _ = page.Close() }()

		Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(1))

		// Reveal the panel first, so the swap has an open panel to lose.
		clickInfoToggle(page, itemID)
		Eventually(func() bool { return infoPanelVisible(page, itemID) }).Should(BeTrue())

		// Force a stream update: a differing payload on the same producer and
		// dedup key updates the item in place, so the stream sends an event. The
		// payload MUST differ — a byte-identical re-push renders identically and
		// the stream sends nothing, so no update would happen.
		repushedID := push("e2e: the card that survives a swap, re-rendered", "e2e-info-survives")
		Expect(repushedID).To(Equal(itemID), "the re-push must update in place, not add a row")

		// Wait for the update to land before asserting: reading straight after
		// the push reads the pre-update card, because the event has not arrived.
		Eventually(func() string { return rowText(page, itemID) }).
			WithTimeout(10 * time.Second).Should(ContainSubstring("re-rendered"))

		// The panel the operator opened is still open, and reports so.
		settle(func(g Gomega) {
			g.Expect(infoPanelVisible(page, itemID)).To(BeTrue())
			g.Expect(infoExpanded(page, itemID)).To(Equal("true"))
		})

		// ⚠️ The load-bearing half: the affordance still works on the updated
		// card, both ways — the rendered-and-inert failure this board shipped
		// once at v0.19.0 is a control that renders but no longer toggles.
		clickInfoToggle(page, itemID)
		Eventually(func() bool { return infoPanelVisible(page, itemID) }).Should(BeFalse())
		Eventually(func() string { return infoExpanded(page, itemID) }).Should(Equal("false"))
		clickInfoToggle(page, itemID)
		Eventually(func() bool { return infoPanelVisible(page, itemID) }).Should(BeTrue())
		Eventually(func() string { return infoExpanded(page, itemID) }).Should(Equal("true"))
	})

	// ⚠️ AC1 and AC4, and both halves need a browser rather than served markup.
	// The reserved corner band is a stylesheet rule, so the served HTML states
	// it; only the browser can say what the ask's text and the four controls
	// actually compute. The payload MUST be long enough to reach the band — a
	// short body would satisfy the non-overlap assertion while the reported
	// defect persists, which the acceptance criterion explicitly forbids.
	//
	// ⚠️ A screenshot cannot be asserted from Go, and the acceptance criterion
	// names one as the OPERATOR's evidence. It is deliberately not produced
	// here: the geometry assertion below is the mechanism, and the operator's
	// own click-through is the evidence.
	It("wraps a long ask clear of the card's corner controls", func() {
		itemID := push(
			"e2e: an ask long enough to run past the card's corner band and wrap "+
				"before the read-aloud control, the corner X, the jump control and "+
				"the i, so it occupies several rendered lines inside the board's column",
			"e2e-corner-band",
		)

		page := newPage("")
		defer func() { _ = page.Close() }()

		// The leading positive, so every assertion below is about a drawn row.
		Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(1))

		// A single-question `message` card renders its ask as `.question`.
		askSelector := rowSelector(itemID) + " .question"
		Expect(page.Locator(askSelector).Count()).To(Equal(1))

		Expect(page.Locator(rowSelector(itemID)).ScrollIntoViewIfNeeded()).To(Succeed())

		// Each control, and the slot it settles in. The identifiers and the
		// positions are frozen: this case asserts them rather than accepting a
		// change to them.
		controls := []struct {
			name     string
			selector string
			right    string
		}{
			{"read-aloud control", speakSelector, "48px"},
			{"corner X", cornerXSelector, "12px"},
			{"jump control", jumpCornerSelector, "84px"},
			{"info control", infoToggleSelector, "120px"},
		}

		// The ask's TEXT box, not its border box — the measurement the
		// acceptance criterion names.
		askBox := textBox(page, askSelector)
		for _, control := range controls {
			selector := rowSelector(itemID) + " " + control.selector

			// ⚠️ The existence check comes first: an absent control would
			// satisfy the non-overlap assertion vacuously.
			Expect(page.Locator(selector).Count()).To(Equal(1), "%s is missing", control.name)

			controlBox, err := page.Locator(selector).BoundingBox()
			Expect(err).NotTo(HaveOccurred())
			Expect(controlBox).NotTo(BeNil())
			Expect(overlaps(askBox, *controlBox)).To(BeFalse(),
				"the ask's text overlaps the %s", control.name)

			// AC4's static half — no control moved to escape the text.
			Expect(computedStyle(page, selector, "top")).To(Equal("10px"),
				"the %s did not keep its settled top", control.name)
			Expect(computedStyle(page, selector, "right")).To(Equal(control.right),
				"the %s did not keep its settled right", control.name)
		}

		// ⚠️ The band is cleared by WRAPPING, not by shrinking the text. The
		// computed size is the `.question` size, unchanged, and the ask still
		// occupies more than one rendered line.
		Expect(computedStyle(page, askSelector, "font-size")).To(Equal("17px"))
		metrics, err := page.Locator(askSelector).Evaluate(`el => {
			const style = getComputedStyle(el);
			return {
				height: el.getBoundingClientRect().height,
				lineHeight: style.lineHeight,
			};
		}`, nil)
		Expect(err).NotTo(HaveOccurred())
		decoded, err := json.Marshal(metrics)
		Expect(err).NotTo(HaveOccurred())
		var measured struct {
			Height     float64 `json:"height"`
			LineHeight string  `json:"lineHeight"`
		}
		Expect(json.Unmarshal(decoded, &measured)).To(Succeed())
		lineHeight, err := strconv.ParseFloat(strings.TrimSuffix(measured.LineHeight, "px"), 64)
		Expect(err).NotTo(HaveOccurred(), "line-height was not a pixel value")
		Expect(measured.Height).To(BeNumerically(">", lineHeight),
			"the ask occupies one line, so the band was not cleared by wrapping")

		// AC4's corner-X half, last, so it disposes of the fixture: the corner
		// X still closes its row.
		//
		// ⚠️ AC4's "every control still works" is already covered elsewhere and
		// is deliberately NOT duplicated here: the read-aloud click by
		// `forwards the utterance to the tts server when the read-aloud control
		// is clicked`, and the info-toggle click by `reveals a card's metadata
		// from the info affordance and reports its state`. This case asserts the
		// corner X because it is the one control those two do not click.
		Expect(page.Locator(rowSelector(itemID) + " " + cornerXSelector).Click()).To(Succeed())
		Eventually(func() int { return rowCount(page, itemID) }).
			WithTimeout(5 * time.Second).Should(Equal(0))
	})

	// ⚠️ Added 2026-11-21 with the dimmed-card corner X. A held card is a
	// `permission` item that is answered but not yet delivered: it renders
	// dimmed, and until this change it carried no X at all, so the operator had
	// no way to clear it from the board. The click must close the item
	// (open -> closed) while keeping the answer it already recorded — the close
	// is not an acknowledgement.
	//
	// ⚠️ The close is refused 409 HELD_CARD_NEVER_ATTEMPTED until a delivery arm
	// has looked at the answer (the operator's 2026-12-13 ruling — see
	// heldCloseAllowed in pkg/attention-store-hold.go), and with an aligned gate
	// the arm delivers within a tick, settling the card `answered` before the
	// click. Clicking right after the answer raced that first look: on master
	// 96fe092b the close landed 76 ms before the arm's delivery and the spec
	// failed (70 passed, 1 failed, the card left `answered`). The card is pushed
	// with a gate the wrapper stub never reports, so the arm records a `retried`
	// attempt and the card STAYS held: the corner X then closes a genuinely held
	// card.
	It("closes a held permission card from its corner X", func() {
		itemID := pushCardFor(e2eSessionID, pkg.PushRequest{
			DedupKey:        "e2e-held-corner-x",
			Payload:         "e2e: the held card's corner X",
			InterruptClass:  pkg.InterruptClass("pick"),
			AnswerMechanism: pkg.PermissionAnswerMechanism,
			// The stub reports req-<session>-1 on its first probe; a gate it
			// never reports makes the arm retry "gate changed under the
			// decision" and leave the card held.
			RequestID: nextPermGate(e2eSessionID) + "-stale",
		})
		// ⚠️ The operator arm: the fixture is OperatorOnly and an operator-target
		// permission card refuses a lower arm (operator-tier gate).
		post("api/1.0/attention/"+itemID+"/answer", map[string]any{
			"answered_by": "operator",
			"decision":    "allow",
		})
		held := getItem(itemID)
		Expect(held.State).To(Equal(pkg.OpenState))
		Expect(held.AnsweredAt).NotTo(BeNil())

		// hide=none: the default view parks dimmed rows, and this card IS one.
		page := newPage("?hide=none")
		defer func() { _ = page.Close() }()

		Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(1))
		class, err := page.Locator(rowSelector(itemID)).GetAttribute("class")
		Expect(err).NotTo(HaveOccurred())
		Expect(class).To(ContainSubstring("dimmed"))

		// ⚠️ Wait for the delivery arm's first look before clicking: the close
		// is admitted only once an attempt is on the trail, and the card must
		// still be held at the click.
		Eventually(func() pkg.DeliveryStatus {
			return deliveryStatus(itemID)
		}, "10s", "50ms").Should(Equal(pkg.RetryingStatus))
		stillHeld := getItem(itemID)
		Expect(stillHeld.State).To(Equal(pkg.OpenState))
		Expect(stillHeld.AnsweredAt).NotTo(BeNil())

		Expect(page.Locator(rowSelector(itemID) + " " + cornerXSelector).Click()).To(Succeed())

		Eventually(func() string { return string(getItem(itemID).State) }).
			WithTimeout(5 * time.Second).Should(Equal("closed"))
		closed := getItem(itemID)
		Expect(closed.AnsweredBy).To(Equal("operator"))
		Expect(closed.Decision).To(Equal(pkg.AllowDecision))
	})

	// ⚠️ AC2's rendered half (b). Its markup half — the provenance div's index
	// being less than the ask's in the served row — belongs to the handler-level
	// prompt; this case is not the whole criterion. ⚠️ A stale stylesheet cannot
	// satisfy this one, which is exactly why the criterion requires both halves:
	// the markup half can be true while the line is painted below the ask by a
	// stylesheet that still places it there.
	It("leads with the navigation line above the ask", func() {
		itemID := push("e2e: the card whose navigation line leads", "e2e-nav-above")

		page := newPage("")
		defer func() { _ = page.Close() }()

		Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(1))

		// The line is rendered, with a value on it: the harness's registry name,
		// which requirement 1 made renderable. Without this positive the offset
		// comparison below could pass on an element that is not the navigation
		// line.
		provenanceLocator := page.Locator(rowSelector(itemID) + " " + provenanceSelector)
		Expect(provenanceLocator.Count()).To(Equal(1))
		provenanceText, err := provenanceLocator.TextContent()
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(provenanceText)).NotTo(BeEmpty())

		Expect(page.Locator(rowSelector(itemID)).ScrollIntoViewIfNeeded()).To(Succeed())

		// The ask is the same selector requirement 4 uses: `push` seeds a
		// single-question `message` card.
		askLocator := page.Locator(rowSelector(itemID) + " .question")
		Expect(askLocator.Count()).To(Equal(1))

		provBox, err := provenanceLocator.BoundingBox()
		Expect(err).NotTo(HaveOccurred())
		askBox, err := askLocator.BoundingBox()
		Expect(err).NotTo(HaveOccurred())
		Expect(provBox).NotTo(BeNil())
		Expect(askBox).NotTo(BeNil())

		// The rendered top offset, in the same row.
		Expect(provBox.Y).To(BeNumerically("<", askBox.Y))
	})

	// The flag control: a per-card form wired to its own endpoint. The
	// discriminating half is that it does NOT answer — the item stays open and
	// answered_at stays absent — so the case counts requests to the answer
	// endpoint as well as reading the stored item back.
	It("flags a misrouted card without answering it, so the item stays open", func() {
		itemID := push("e2e: the misrouted card", "e2e-flag-misrouted")

		page := newPage("")
		defer func() { _ = page.Close() }()

		var answers int64
		Expect(page.Route(answerPattern, func(route playwright.Route) {
			atomic.AddInt64(&answers, 1)
			_ = route.Continue()
		})).To(Succeed())

		Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(1))

		flagForm := rowSelector(itemID) + " form[data-flag-control]"
		Expect(page.Locator(flagForm + " input[name=reason]").Fill("asked the wrong team")).
			To(Succeed())
		Expect(page.Locator(flagForm + " button[type=submit]").Click()).To(Succeed())

		// The row leaves the default view, which is the client filter reacting
		// to the mark the streamed row carries.
		Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(0))
		Consistently(func() int64 { return atomic.LoadInt64(&answers) }).
			Should(Equal(int64(0)), "the flag form made an answer request")

		item := getItem(itemID)
		Expect(item.State).To(Equal(pkg.OpenState))
		Expect(item.FlagReason).To(Equal("asked the wrong team"))
		Expect(item.AnsweredAt).To(BeNil())
	})

	// The per-row restore, which a global unpark cannot satisfy. The answered
	// card is flagged while still open and then answered, so it carries BOTH
	// marks: turning the flag filter off must not restore it while the answered
	// filter is still on.
	It(
		"restores only the flagged card when the flag filter is turned off, leaving answered rows parked",
		func() {
			openID := push("e2e: the open flagged card", "e2e-flag-restore-open")
			answeredID := push("e2e: the answered flagged card", "e2e-flag-restore-answered")

			// Flag first, then answer: a flag is refused on an answered item, and
			// the pair must coexist for the both-marks row.
			post("api/1.0/attention/"+answeredID+"/flag", map[string]any{"reason": "misrouted"})
			answer(answeredID)

			page := newPage("")
			defer func() { _ = page.Close() }()

			Eventually(func() int { return rowCount(page, openID) }).Should(Equal(1))
			Eventually(func() int { return rowCount(page, answeredID) }).Should(Equal(0))

			// The open card is flagged through the API so the case isolates the
			// switch click rather than driving a second form.
			post("api/1.0/attention/"+openID+"/flag", map[string]any{"reason": "misrouted"})
			Eventually(func() int { return rowCount(page, openID) }).Should(Equal(0))

			// Flag filter off. The open flagged card returns; the answered-and-flagged
			// card stays parked, which is visible(false, true) beside
			// visible(true, true).
			Expect(page.Locator("[data-flag-filter]").Click()).To(Succeed())
			Eventually(func() int { return rowCount(page, openID) }).Should(Equal(1))
			Consistently(func() int { return rowCount(page, answeredID) }).Should(Equal(0))

			// Flag filter back on, then unflag: the parked entry's own mark is
			// re-derived from the streamed row and the filter re-run, so the card
			// returns rather than staying parked at a stale mark.
			Expect(page.Locator("[data-flag-filter]").Click()).To(Succeed())
			post("api/1.0/attention/"+openID+"/unflag", map[string]any{})
			Eventually(func() int { return rowCount(page, openID) }).Should(Equal(1))
		},
	)

	// The two switches are independent (§ Two filters). Turning the flag switch
	// on at hide=none must write only `flags` and leave the answered filter
	// where the operator put it, and the switch must not be disabled: a disabled
	// control with no explanation reads as broken.
	It("writes only flags when the flag switch is turned on at hide=none", func() {
		openID := push("e2e: the open card at hide=none", "e2e-flag-independent-open")
		answeredID := push("e2e: the answered card at hide=none", "e2e-flag-independent-answered")
		answer(answeredID)

		page := newPage("/?hide=none")
		defer func() { _ = page.Close() }()

		Eventually(func() int { return rowCount(page, openID) }).Should(Equal(1))
		Eventually(func() int { return rowCount(page, answeredID) }).Should(Equal(1))

		flagSwitch := page.Locator("[data-flag-filter]")
		// Arriving at ?hide=none leaves the flag filter ON — that is the fix.
		Expect(flagSwitch.GetAttribute("aria-checked")).To(Equal("true"))

		// Turn it OFF: the flag parameter moves, the answered parameter does not.
		Expect(flagSwitch.Click()).To(Succeed())
		Eventually(func() string { return page.URL() }).Should(ContainSubstring("flags=none"))
		Expect(page.URL()).To(ContainSubstring("hide=none"))
		Expect(flagSwitch.GetAttribute("aria-checked")).To(Equal("false"))

		// Turn it back ON: still only the flag parameter is written.
		Expect(flagSwitch.Click()).To(Succeed())
		Eventually(func() string { return page.URL() }).Should(ContainSubstring("flags=flagged"))
		Expect(page.URL()).To(ContainSubstring("hide=none"))
		Expect(flagSwitch.GetAttribute("aria-checked")).To(Equal("true"))

		// The answered records stay on screen throughout — this switch never
		// re-hides them.
		Consistently(func() int { return rowCount(page, answeredID) }).Should(Equal(1))

		disabled, err := flagSwitch.IsDisabled()
		Expect(err).NotTo(HaveOccurred())
		Expect(disabled).To(BeFalse())
	})

	// The live half of the decoupling: picking the Hide none level in a browser
	// must leave the flag switch on and keep flagged cards parked. The server
	// render alone cannot show this — it is the client state that used to
	// recompute flagsOn from hideOn.
	It(
		"keeps the flag switch on and flagged rows parked when the Hide none level is picked",
		func() {
			answeredID := push("e2e: the answered card to un-hide", "e2e-decouple-answered")
			flaggedID := push("e2e: the open flagged card to keep parked", "e2e-decouple-flagged")
			answer(answeredID)
			post("api/1.0/attention/"+flaggedID+"/flag", map[string]any{"reason": "misrouted"})

			page := newPage("")
			defer func() { _ = page.Close() }()

			hideAll := page.Locator(hideAllSelector)
			hideNone := page.Locator(hideNoneSelector)
			flagSwitch := page.Locator("[data-flag-filter]")

			// The landing state for this page: both filters on (newPage opts into
			// the all-kinds view, so this case is not about the kind filter).
			Eventually(func() (string, error) {
				return hideAll.GetAttribute("aria-checked")
			}).Should(Equal("true"))
			Expect(flagSwitch.GetAttribute("aria-checked")).To(Equal("true"))
			Eventually(func() int { return rowCount(page, answeredID) }).Should(Equal(0))
			Eventually(func() int { return rowCount(page, flaggedID) }).Should(Equal(0))

			// Un-hide the answered records.
			Expect(hideNone.Click()).To(Succeed())
			Eventually(func() string { return page.URL() }).Should(ContainSubstring("hide=none"))
			Eventually(func() int { return rowCount(page, answeredID) }).Should(Equal(1))

			// The flag switch is untouched, and the flagged card is still parked —
			// the flood control survives an un-hide.
			Expect(flagSwitch.GetAttribute("aria-checked")).To(Equal("true"))
			Consistently(func() int { return rowCount(page, flaggedID) }).Should(Equal(0))
			Expect(page.URL()).NotTo(ContainSubstring("flags="))
		},
	)

	// The flag is reversible from the card it was written on, and that card is
	// the only place the undo can be reached: the default view parks it, so the
	// control lives behind the flag filter's off position. The round trip is
	// asserted through the stored record AND the render — the record proves the
	// endpoint ran, and the switch proves the card is no longer parked.
	It("unflags a misrouted card from its own control and returns it to the default view", func() {
		itemID := push("e2e: the card to unflag", "e2e-unflag-control")

		page := newPage("")
		defer func() { _ = page.Close() }()

		flagForm := rowSelector(itemID) + " form[data-flag-control]"
		Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(1))
		Expect(page.Locator(flagForm + " input[name=reason]").Fill("asked the wrong team")).
			To(Succeed())
		Expect(page.Locator(flagForm + " button[type=submit]").Click()).To(Succeed())
		Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(0))

		// Reveal the parked card. The flag filter is the narrow reveal; the
		// answered filter stays on, so only flagged cards return.
		Expect(page.Locator("[data-flag-filter]").Click()).To(Succeed())
		Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(1))

		Expect(page.Locator(rowSelector(itemID) + " button[data-unflag]").Click()).To(Succeed())
		Eventually(func() string { return getItem(itemID).FlagReason }).Should(BeEmpty())

		// Back to the default view's filters: an unflagged card is no longer
		// parked, which is the half a cleared field alone cannot show. The click
		// re-reads the board asynchronously, so wait for the row to render before
		// asserting it stays — a bare Consistently here reads the pre-re-read DOM
		// (0 rows at 0.004 s, the v0.161.0 failure).
		Expect(page.Locator("[data-flag-filter]").Click()).To(Succeed())
		Eventually(func() int { return rowCount(page, itemID) }).Should(Equal(1))
		Consistently(func() int { return rowCount(page, itemID) }).Should(Equal(1))
	})
})
