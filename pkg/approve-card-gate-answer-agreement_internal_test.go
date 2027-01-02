// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

const (
	// agreementManagerSession is the invented manager session that owns the goal
	// "Some Goal" — the subject a manager-targeted card is routed to.
	agreementManagerSession = "aaaaaaaa-1111-4111-8111-111111111111"
	// agreementProducerSession is the invented worker session that raises the
	// approve cards in the table.
	agreementProducerSession = "bbbbbbbb-2222-4222-8222-222222222222"
	// agreementGoal is the goal both the store resolver and the manager subject
	// name.
	agreementGoal = "Some Goal"
)

// agreementShape is one card shape in the agreement table. The invariant under
// test is that the store never routes a card to a manager tier while
// gate-answer-check refuses it to every manager.
type agreementShape struct {
	name    string
	command string
	risk    pkg.Risk
}

// agreementShapes covers the approve card shapes this fix concerns: the
// own-daemon install commands, the control commands, the two store-side command
// rules (operator word and script file), each at the approve-run helper's
// stored `risk: risk` and at a non-risk declaration.
var agreementShapes = []agreementShape{
	{
		"own-daemon upgrade attention-controller, risk class",
		ownDaemonUpgradeAttentionController,
		pkg.ElevatedRisk,
	},
	{
		"own-daemon upgrade claude-wrapper, risk class",
		ownDaemonUpgradeClaudeWrapper,
		pkg.ElevatedRisk,
	},
	{
		"own-daemon upgrade attention-controller, routine",
		ownDaemonUpgradeAttentionController,
		pkg.RoutineRisk,
	},
	{"brew info control, risk class", "brew info attention-controller", pkg.ElevatedRisk},
	{"brew info control, routine", "brew info attention-controller", pkg.RoutineRisk},
	{"other cask install, risk class", "brew install --cask firefox", pkg.ElevatedRisk},
	{"other cask install, routine", "brew install --cask firefox", pkg.RoutineRisk},
	{"harmless read-only, risk class", "ls -la", pkg.ElevatedRisk},
	{"harmless read-only, routine", "ls -la", pkg.RoutineRisk},
	{"operator word, risk class", "make apply", pkg.ElevatedRisk},
	{"operator word, routine", "make apply", pkg.RoutineRisk},
	{"script file, risk class", "bash /tmp/run.sh", pkg.ElevatedRisk},
	{"script file, routine", "bash /tmp/run.sh", pkg.RoutineRisk},
}

// agreementClaudeWrapper returns the installed claude-wrapper binary, or "" when
// claude-supervisor is not installed on this machine. The agreement spec drives
// the real gate-answer-check binary, so it skips on CI runners that have none.
func agreementClaudeWrapper() string {
	if path, err := exec.LookPath("claude-wrapper"); err == nil {
		return path
	}
	if _, err := os.Stat("/opt/homebrew/bin/claude-wrapper"); err == nil {
		return "/opt/homebrew/bin/claude-wrapper"
	}
	return ""
}

// agreementGateAnswerCheck runs the installed `claude-wrapper gate-answer-check`
// against the fake store the test serves and returns its verdict.
func agreementGateAnswerCheck(
	wrapper string,
	itemID string,
) (string, string) {
	cmd := exec.Command(
		wrapper,
		"gate-answer-check",
		"--self", agreementManagerSession,
		"--item", itemID,
		"--dry",
	)
	cmd.Env = os.Environ()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	Expect(err).To(BeNil(), "gate-answer-check failed: %s", stderr.String())

	var verdict, why string
	for _, line := range strings.Split(stdout.String(), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var parsed map[string]any
		if json.Unmarshal([]byte(trimmed), &parsed) != nil {
			continue
		}
		if value, ok := parsed["verdict"].(string); ok {
			verdict = value
		}
		if value, ok := parsed["why"].(string); ok {
			why = value
		}
	}
	Expect(verdict).NotTo(BeEmpty(), "gate-answer-check printed no verdict: %s", stdout.String())
	return verdict, why
}

var _ = Describe("the store's first target agrees with gate-answer-check", func() {
	var (
		ctx context.Context
		db  libboltkv.DB
		now libtime.DateTime
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
		now = libtime.NewCurrentDateTime().Now()
	})

	buildStore := func(tierer pkg.PermissionTierer) pkg.AttentionStore {
		owner := pkg.NewOwnerTier(pkg.NewSessionLedgerStore(db), &stubGoalScope{
			subjects: map[string]stubSubject{
				agreementProducerSession: {goal: agreementGoal, ok: true},
			},
		}, sessionRecordStoreWith(sessionRecord(
			agreementProducerSession, pkg.WorkerSessionRecordRole, "goal:"+agreementGoal,
		)))
		checker := &mocks.SessionLivenessChecker{}
		checker.IsLiveReturns(true)
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
		return pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			checker,
			clock,
			libtime.Duration(15*60*1e9),
			pkg.WithOwnerTier(owner),
			pkg.WithPermissionTier(tierer),
		)
	}

	pushApprove := func(store pkg.AttentionStore, command string, risk pkg.Risk, dedup string) *pkg.Item {
		expires := now.Add(libtime.Duration(2 * 60 * 60 * 1e9))
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(agreementProducerSession),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("owner:" + agreementProducerSession),
			DedupKey:        pkg.DedupKey(dedup),
			InterruptClass:  pkg.ApproveInterruptClass,
			Risk:            risk,
			Payload:         approveCardPayload(command, approveCardCwd, ""),
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "run it", Recommended: true},
				{Label: "no"},
			},
			ExpiresAt: &expires,
		})
		Expect(err).To(BeNil())
		return item
	}

	It("never manager-targets a card gate-answer-check refuses to every manager", func() {
		wrapper := agreementClaudeWrapper()
		if wrapper == "" {
			Skip(
				"claude-supervisor is not installed here — the agreement spec drives its gate-answer-check",
			)
		}
		tierer := pkg.NewDefaultPermissionTierer("")
		if tierer == nil {
			Skip(
				"claude-supervisor permission classifier absent; cannot drive the store's real classifier",
			)
		}

		// The fake vault tree: one task page stamped with the producer (so the
		// manager's brief is exactly one page) and one goal page stamped with the
		// manager (so the manager's subject is goal:Some Goal).
		vaultsRoot := GinkgoT().TempDir()
		vaultRoot := filepath.Join(vaultsRoot, "v")
		Expect(os.MkdirAll(filepath.Join(vaultRoot, "25 Tasks"), 0o755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultRoot, "24 Goals"), 0o755)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(vaultRoot, "25 Tasks", "Own Task.md"),
			[]byte(
				"---\nclaude_session_id: "+agreementProducerSession+"\n---\n\n# Impact\n\nstub\n",
			),
			0o644,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(vaultRoot, "24 Goals", agreementGoal+".md"),
			[]byte(
				"---\nclaude_session_id: "+agreementManagerSession+"\n---\n\n# Tasks\n\n- [ ] [[Own Task]]\n",
			),
			0o644,
		)).To(Succeed())

		stateDir := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(stateDir, "claude-supervisor"), 0o755)).To(Succeed())
		holdsPath := filepath.Join(stateDir, "claude-supervisor", "session-holds.json")
		Expect(os.WriteFile(holdsPath, []byte(`{"holds":{}}`), 0o644)).To(Succeed())

		var currentItem pkg.Item
		var currentItemMu sync.Mutex
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasPrefix(r.URL.Path, "/api/1.0/attention/"):
				currentItemMu.Lock()
				item := currentItem
				currentItemMu.Unlock()
				_ = json.NewEncoder(w).Encode(item)
			case r.URL.Path == "/api/1.0/session-ledger":
				_, _ = w.Write([]byte(`[{"session_id":"` + agreementProducerSession +
					`","spawner_session_id":"` + agreementManagerSession + `"}]`))
			case r.URL.Path == "/api/1.0/sessions":
				_, _ = w.Write([]byte(`{"sessions":[]}`))
			case r.URL.Path == "/api/1.0/session-record":
				_, _ = w.Write([]byte(`[{"session_id":"` + agreementManagerSession +
					`","live":true,"activity":"working"}]`))
			case r.URL.Path == "/api/v1/vaults":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{{
						"name": "v", "path": vaultRoot,
						"tasks_dir": "25 Tasks", "goals_dir": "24 Goals", "topics_dir": "23 Topics",
					}},
					"total": 1,
				})
			case r.URL.Path == "/api/v1/tasks":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{{
						"id": "Own Task", "title": "Own Task", "path": "25 Tasks/Own Task.md",
						"vault": "v", "status": "in_progress",
						"claude_session_id": agreementProducerSession,
						"goals":             []string{"[[" + agreementGoal + "]]"},
					}},
					"total": 1,
				})
			case r.URL.Path == "/api/v1/goals":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{{
						"id": agreementGoal, "title": agreementGoal,
						"path": "24 Goals/" + agreementGoal + ".md", "vault": "v",
						"claude_session_id": agreementManagerSession,
					}},
					"total": 1,
				})
			case r.URL.Path == "/api/v1/topics":
				_, _ = w.Write([]byte(`{"items":[],"total":0}`))
			case strings.HasPrefix(r.URL.Path, "/api/v1/goals/") && strings.HasSuffix(r.URL.Path, "/content"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"frontmatter": map[string]any{"claude_session_id": agreementManagerSession},
					"body":        "# Tasks\n\n- [ ] [[Own Task]]\n",
					"members":     []string{},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		DeferCleanup(server.Close)

		GinkgoT().Setenv("CLAUDE_CODE_SESSION_ID", agreementManagerSession)
		GinkgoT().Setenv("ATTENTION_STORE_URL", server.URL)
		GinkgoT().Setenv("CLAUDE_WRAPPER_URL", server.URL)
		GinkgoT().Setenv("VAULT_API_URL", server.URL+"/api/v1")
		GinkgoT().Setenv("SUPERVISOR_VAULTS_ROOT", vaultsRoot)
		GinkgoT().Setenv("OBSIDIAN_DIR", vaultsRoot)
		GinkgoT().Setenv("XDG_STATE_HOME", stateDir)
		GinkgoT().Setenv("SUPERVISOR_SESSION_HOLDS", holdsPath)

		store := buildStore(tierer)
		for i, shape := range agreementShapes {
			item := pushApprove(
				store,
				shape.command,
				shape.risk,
				"command-approval:agreement-"+string(rune('a'+i)),
			)
			currentItemMu.Lock()
			currentItem = *item
			currentItemMu.Unlock()

			verdict, why := agreementGateAnswerCheck(wrapper, string(item.ItemID))

			if !item.Target.IsOperator() {
				Expect(verdict).To(Equal("answerable"),
					"shape %q: store targeted %q but gate-answer-check refused it: %s",
					shape.name, item.Target, why)
			} else {
				Expect(verdict).To(Equal("escalate"),
					"shape %q: store targeted operator but gate-answer-check answered it: %s",
					shape.name, why)
			}
		}
	})
})
