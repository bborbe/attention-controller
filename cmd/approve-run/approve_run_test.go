// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// testItemID is a well-formed 32-hex store item id.
var testItemID = strings.Repeat("a", storeItemIDLen)

// fakeClock is a controllable Clock. Timer fires immediately so the poll loop
// iterates without a real sleep; Now does not advance, so a zero wait reaches
// its deadline on the first pass.
type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) Timer(time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	ch <- c.now
	return ch
}

// fakeStore is a recording storeClient.
type fakeStore struct {
	getFunc      func(context.Context, pkg.ItemID) (*pkg.Item, error)
	postFunc     func(context.Context, pkg.PushRequest) (pkg.Item, error)
	listFunc     func(context.Context) ([]pkg.Item, error)
	deliveryFunc func(context.Context, pkg.ItemID) (*pkg.DeliveryReport, error)
	posts        []pkg.PushRequest
	gets         []pkg.ItemID
	lists        int
	attempts     []attemptCall
	recordErr    error
}

// Delivery returns the configured report, or an absent-attempt report when
// unset — the shape the store's attempt route returns for a card with no
// attempt yet.
func (s *fakeStore) Delivery(
	ctx context.Context,
	itemID pkg.ItemID,
) (*pkg.DeliveryReport, error) {
	if s.deliveryFunc != nil {
		return s.deliveryFunc(ctx, itemID)
	}
	return &pkg.DeliveryReport{Status: pkg.NeverAttemptedStatus}, nil
}

// List returns the configured items, or an empty list.
func (s *fakeStore) List(ctx context.Context) ([]pkg.Item, error) {
	s.lists++
	if s.listFunc != nil {
		return s.listFunc(ctx)
	}
	return nil, nil
}

// attemptCall is one RecordAttempt invocation, kept so a spec can prove the
// client told the store the answer was consumed.
type attemptCall struct {
	ItemID             pkg.ItemID
	Carrier            string
	Outcome            pkg.DeliveryOutcome
	Reason             string
	TargetSession      string
	ExecutedBy         string
	ExpectedAnsweredAt *libtime.DateTime
}

func (s *fakeStore) RecordAttempt(
	_ context.Context,
	itemID pkg.ItemID,
	carrier string,
	outcome pkg.DeliveryOutcome,
	reason string,
	targetSession string,
	executedBy string,
	expectedAnsweredAt *libtime.DateTime,
) error {
	if s.recordErr != nil {
		return s.recordErr
	}
	s.attempts = append(s.attempts, attemptCall{
		ItemID:             itemID,
		Carrier:            carrier,
		Outcome:            outcome,
		Reason:             reason,
		TargetSession:      targetSession,
		ExecutedBy:         executedBy,
		ExpectedAnsweredAt: expectedAnsweredAt,
	})
	return nil
}

func (s *fakeStore) Get(ctx context.Context, itemID pkg.ItemID) (*pkg.Item, error) {
	s.gets = append(s.gets, itemID)
	if s.getFunc != nil {
		return s.getFunc(ctx, itemID)
	}
	return nil, pkg.ErrItemNotFound
}

func (s *fakeStore) Post(ctx context.Context, request pkg.PushRequest) (pkg.Item, error) {
	s.posts = append(s.posts, request)
	if s.postFunc != nil {
		return s.postFunc(ctx, request)
	}
	return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
}

// fakeRunner records every command it is asked to run.
type fakeRunner struct {
	rc    int
	err   error
	calls []string
	onRun func()
}

func (r *fakeRunner) Run(_ context.Context, cmd, _ string) (int, error) {
	r.calls = append(r.calls, cmd)
	if r.onRun != nil {
		r.onRun()
	}
	return r.rc, r.err
}

// answeredCard builds an item already answered with label.
func answeredCard(cmd, cwd, label string) *pkg.Item {
	return &pkg.Item{
		ItemID:         pkg.ItemID(testItemID),
		ProducerID:     pkg.ProducerID("producer-1"),
		State:          pkg.AnsweredState,
		Payload:        pkg.Payload(renderPayload(cmd, cwd, "")),
		Answer:         &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: label},
		AnsweredBy:     "operator",
		AnsweredClient: &pkg.AnsweredClient{UserAgent: "board", RemoteAddr: "127.0.0.1"},
	}
}

var _ = Describe("approve-run", func() {
	var (
		ctx   context.Context
		dir   string
		store *fakeStore
		run_  *fakeRunner
		clock *fakeClock
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		dir, err = os.MkdirTemp("", "approve-run-test")
		Expect(err).NotTo(HaveOccurred())
		store = &fakeStore{}
		run_ = &fakeRunner{}
		clock = &fakeClock{now: time.Now()}
	})

	AfterEach(func() {
		_ = os.RemoveAll(dir)
	})

	newOptions := func(cmd string) options {
		return options{
			Cmd:       cmd,
			Cwd:       dir,
			Wait:      0,
			Interval:  minInterval,
			SessionID: "session-1",
			StateDir:  dir,
			Stdout:    &bytes.Buffer{},
			Stderr:    &bytes.Buffer{},
			Store:     store,
			Runner:    run_,
			Clock:     clock,
		}
	}

	stdoutOf := func(opts options) string {
		buffer, ok := opts.Stdout.(*bytes.Buffer)
		Expect(ok).To(BeTrue())
		return buffer.String()
	}

	Describe("output tokens and exit codes", func() {
		It("runs the command and passes its own exit code through", func() {
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return answeredCard("echo hi", dir, approveLabel), nil
			}
			run_.rc = 7

			opts := newOptions("echo hi")
			code := run(ctx, opts)

			Expect(code).To(Equal(7))
			Expect(stdoutOf(opts)).To(ContainSubstring("CARD: " + testItemID))
			Expect(stdoutOf(opts)).To(ContainSubstring("APPROVED: " + testItemID))
			Expect(stdoutOf(opts)).To(ContainSubstring("EXIT: 7"))
			Expect(run_.calls).To(Equal([]string{"echo hi"}))
		})

		It("records the answer as delivered before running, so it is not re-delivered", func() {
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return answeredCard("echo hi", dir, approveLabel), nil
			}

			opts := newOptions("echo hi")
			// ⚠️ Assert the receipt EXISTS at the moment the command starts, not only
			// after run() returns: a record moved to after execution would still pass
			// a post-run length check while leaving the duplicate-delivery window open.
			run_.onRun = func() {
				Expect(store.attempts).To(HaveLen(1))
			}
			code := run(ctx, opts)

			Expect(code).To(Equal(0))
			Expect(store.attempts).To(HaveLen(1))
			Expect(store.attempts[0].ItemID).To(Equal(pkg.ItemID(testItemID)))
			Expect(store.attempts[0].Carrier).To(Equal(consumedCarrier))
			Expect(store.attempts[0].Outcome).To(Equal(pkg.DeliveredOutcome))
			// ⚠️ The target is the ASKER, never the session that ran the helper.
			// `answeredCard` asks as producer-1 while `newOptions` executes as
			// session-1, so this is the executor-differs-from-asker case by
			// construction — a record naming session-1 here would be the misroute
			// measured on 8 cards over 2026-12-01..08.
			Expect(store.attempts[0].TargetSession).To(Equal("producer-1"))
			Expect(store.attempts[0].ExecutedBy).To(Equal("session-1"))
		})

		It("records the asker as the target when another session executes the card", func() {
			// The asker and the executor are DIFFERENT sessions. The record must
			// name the asker as the target — the delivery question is "did the
			// answer reach the session that asked" — and carry the executor beside
			// it so the acting session is still visible.
			card := answeredCard("echo hi", dir, approveLabel)
			card.ProducerID = pkg.ProducerID("asker-session")
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return card, nil
			}

			opts := newOptions("echo hi")
			opts.SessionID = "executor-session"
			code := run(ctx, opts)

			Expect(code).To(Equal(0))
			Expect(store.attempts).To(HaveLen(1))
			Expect(store.attempts[0].TargetSession).To(Equal("asker-session"))
			Expect(store.attempts[0].ExecutedBy).To(Equal("executor-session"))
		})

		It("refuses to run when the card was reopened since the approval was read", func() {
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return answeredCard("echo hi", dir, approveLabel), nil
			}
			// The store refused the receipt because the answer was superseded: the
			// command must not run against a stale answer.
			store.recordErr = errAnswerSuperseded

			opts := newOptions("echo hi")
			code := run(ctx, opts)

			Expect(code).To(Equal(exitRefused))
			Expect(stdoutOf(opts)).To(ContainSubstring("reopened"))
			Expect(run_.calls).To(BeEmpty())
		})

		It("declines without running", func() {
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return answeredCard("echo hi", dir, declineLabel), nil
			}

			opts := newOptions("echo hi")
			code := run(ctx, opts)

			Expect(code).To(Equal(exitDeclined))
			Expect(stdoutOf(opts)).To(ContainSubstring("DECLINED: " + testItemID))
			Expect(run_.calls).To(BeEmpty())
		})

		It("hides without running", func() {
			item := answeredCard("echo hi", dir, "")
			item.Answer = &pkg.Answer{Kind: pkg.HiddenAnswerKind}
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return item, nil }

			opts := newOptions("echo hi")
			code := run(ctx, opts)

			Expect(code).To(Equal(exitHidden))
			Expect(stdoutOf(opts)).To(ContainSubstring("HIDDEN: " + testItemID))
			Expect(run_.calls).To(BeEmpty())
		})

		It("pends when unanswered past the wait", func() {
			open := answeredCard("echo hi", dir, "")
			open.State = pkg.OpenState
			open.Answer = nil
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return open, nil }

			opts := newOptions("echo hi")
			code := run(ctx, opts)

			Expect(code).To(Equal(exitPending))
			Expect(stdoutOf(opts)).To(ContainSubstring("PENDING: " + testItemID))
			Expect(run_.calls).To(BeEmpty())
		})

		It("fails when the store errors", func() {
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return nil, errors.New("boom")
			}

			opts := newOptions("echo hi")
			code := run(ctx, opts)

			Expect(code).To(Equal(exitStoreFailure))
			Expect(stdoutOf(opts)).To(ContainSubstring("FAILED:"))
			Expect(run_.calls).To(BeEmpty())
		})
	})

	Describe("the command is parsed back out of the card", func() {
		It("refuses when the card's command is not the one posted", func() {
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return answeredCard("make buca", dir, approveLabel), nil
			}

			opts := newOptions("make test")
			code := run(ctx, opts)

			Expect(code).To(Equal(exitRefused))
			Expect(stdoutOf(opts)).To(ContainSubstring("REFUSED:"))
			Expect(run_.calls).To(BeEmpty())
		})

		It("refuses a card with no readable command", func() {
			item := answeredCard("echo hi", dir, approveLabel)
			item.Payload = pkg.Payload("no fenced block here")
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return item, nil }

			opts := newOptions("echo hi")
			code := run(ctx, opts)

			Expect(code).To(Equal(exitRefused))
			Expect(run_.calls).To(BeEmpty())
		})
	})

	Describe("attribution guards", func() {
		It("refuses an answer with no answered_client", func() {
			item := answeredCard("echo hi", dir, approveLabel)
			item.AnsweredClient = nil
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return item, nil }

			opts := newOptions("echo hi")
			code := run(ctx, opts)

			Expect(code).To(Equal(exitRefused))
			Expect(stdoutOf(opts)).To(ContainSubstring("answered_client"))
			Expect(run_.calls).To(BeEmpty())
		})

		It("refuses an automation answer", func() {
			automated := true
			item := answeredCard("echo hi", dir, approveLabel)
			item.AnsweredClient.Automation = &automated
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return item, nil }

			opts := newOptions("echo hi")
			code := run(ctx, opts)

			Expect(code).To(Equal(exitRefused))
			Expect(stdoutOf(opts)).To(ContainSubstring("automation: true"))
			Expect(run_.calls).To(BeEmpty())
		})

		// SC3 — the automation guard is never widened. A card the classifier
		// reserved for the operator (target `operator`) whose answer claims
		// automation still refuses; relaxing the guard for the manager tier must
		// not touch the operator tier.
		It("refuses an automation answer on an operator-tier card", func() {
			automated := true
			item := answeredCard("git push --force origin master", dir, approveLabel)
			item.Target = pkg.OperatorTarget
			item.AnsweredClient.Automation = &automated
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return item, nil }

			opts := newOptions("git push --force origin master")
			code := run(ctx, opts)

			Expect(code).To(Equal(exitRefused))
			Expect(stdoutOf(opts)).To(ContainSubstring("automation: true"))
			Expect(stdoutOf(opts)).To(ContainSubstring("gate is not released"))
			Expect(run_.calls).To(BeEmpty())
		})

		It("refuses self-approval by the poster", func() {
			item := answeredCard("echo hi", dir, approveLabel)
			item.AnsweredBy = "producer-1"
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return item, nil }

			opts := newOptions("echo hi")
			code := run(ctx, opts)

			Expect(code).To(Equal(exitRefused))
			Expect(stdoutOf(opts)).To(ContainSubstring("self-approval"))
			Expect(run_.calls).To(BeEmpty())
		})
	})

	Describe("the decline cooldown", func() {
		It("does not re-ask inside the cooldown", func() {
			cmd := "echo hi"
			absDir, err := filepath.Abs(dir)
			Expect(err).NotTo(HaveOccurred())
			key := stateKey(cmd, absDir)
			Expect(
				saveState(ctx, dir, key, state{ItemID: testItemID, DeclinedAt: nowISO(time.Now())}),
			).
				To(Succeed())

			opts := newOptions(cmd)
			code := run(ctx, opts)

			Expect(code).To(Equal(exitDeclined))
			Expect(stdoutOf(opts)).To(ContainSubstring("not re-asking inside"))
			Expect(store.posts).To(BeEmpty())
			Expect(run_.calls).To(BeEmpty())
		})

		// SC4's decline split. A manager decline and an operator decline are two
		// different signals: only the operator's starts the cooldown, because the
		// cooldown exists to stop re-asking the operator and a manager's no is not
		// the operator's. The two are separated by token and exit code so the
		// worker's re-post arm can act on the manager case.
		It("starts the operator cooldown on an operator decline", func() {
			cmd := "echo hi"
			item := answeredCard(cmd, dir, declineLabel)
			item.Target = pkg.OperatorTarget
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return item, nil }

			opts := newOptions(cmd)
			code := run(ctx, opts)

			Expect(code).To(Equal(exitDeclined))
			Expect(stdoutOf(opts)).To(ContainSubstring("DECLINED: " + testItemID))
			Expect(stdoutOf(opts)).NotTo(ContainSubstring("DECLINED (manager)"))
			Expect(run_.calls).To(BeEmpty())

			absDir, err := filepath.Abs(dir)
			Expect(err).NotTo(HaveOccurred())
			Expect(loadState(dir, stateKey(cmd, absDir)).DeclinedAt).NotTo(BeEmpty(),
				"an operator decline must write the cooldown")
		})

		It("does not start the operator cooldown on a manager decline", func() {
			cmd := "echo hi"
			item := answeredCard(cmd, dir, declineLabel)
			item.Target = pkg.Target("goal:Some Goal")
			item.AnsweredBy = "supervisor:gate-answerer"
			item.ResolvedBy = "manager-session"
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return item, nil }

			opts := newOptions(cmd)
			code := run(ctx, opts)

			Expect(code).To(Equal(exitManagerDeclined))
			Expect(stdoutOf(opts)).To(ContainSubstring("DECLINED (manager): " + testItemID))
			Expect(stdoutOf(opts)).NotTo(ContainSubstring("not re-asking inside"))
			Expect(run_.calls).To(BeEmpty())

			absDir, err := filepath.Abs(dir)
			Expect(err).NotTo(HaveOccurred())
			Expect(loadState(dir, stateKey(cmd, absDir)).DeclinedAt).To(BeEmpty(),
				"a manager decline must not write the operator decline cooldown")
		})
	})

	Describe("single-use used_at", func() {
		It("writes used_at before the command starts", func() {
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return answeredCard("echo hi", dir, approveLabel), nil
			}
			var usedAtAtRun string
			run_.onRun = func() {
				absDir, _ := filepath.Abs(dir)
				usedAtAtRun = loadState(dir, stateKey("echo hi", absDir)).UsedAt
			}

			opts := newOptions("echo hi")
			code := run(ctx, opts)

			Expect(code).To(Equal(exitOK))
			Expect(usedAtAtRun).NotTo(BeEmpty(), "used_at must be written before the command runs")
		})
	})

	Describe("resume and expect-option citation", func() {
		It("refuses a malformed item id", func() {
			opts := newOptions("")
			opts.Resume = "not-hex"
			code := run(ctx, opts)

			Expect(code).To(Equal(exitRefused))
			Expect(store.gets).To(BeEmpty())
		})

		It("refuses a citation that resolves to no item", func() {
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return nil, pkg.ErrItemNotFound
			}
			opts := newOptions("")
			opts.Resume = testItemID
			code := run(ctx, opts)

			Expect(code).To(Equal(exitRefused))
			Expect(stdoutOf(opts)).To(ContainSubstring("no store item"))
		})

		It("refuses a citation answered with a different option", func() {
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return answeredCard("echo hi", dir, declineLabel), nil
			}
			opts := newOptions("")
			opts.Resume = testItemID
			opts.ExpectOption = approveLabel
			code := run(ctx, opts)

			Expect(code).To(Equal(exitRefused))
			Expect(stdoutOf(opts)).To(ContainSubstring("expected"))
			Expect(run_.calls).To(BeEmpty())
		})

		It("runs when the citation matches", func() {
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return answeredCard("echo hi", dir, approveLabel), nil
			}
			run_.rc = 0
			opts := newOptions("")
			opts.Resume = testItemID
			opts.ExpectOption = approveLabel
			code := run(ctx, opts)

			Expect(code).To(Equal(exitOK))
			Expect(run_.calls).To(Equal([]string{"echo hi"}))
		})
	})

	Describe("the secret-leak refusal", func() {
		It("refuses a command that prints a secret", func() {
			opts := newOptions("kubectl get secret foo -o yaml")
			code := run(ctx, opts)

			Expect(code).To(Equal(exitRefused))
			Expect(stdoutOf(opts)).To(ContainSubstring("Secret/ConfigMap"))
			Expect(store.posts).To(BeEmpty())
		})
	})
})

var _ = Describe("httpStoreClient.RecordAttempt", func() {
	It("posts the delivery record to the attempt route", func() {
		type captured struct {
			method string
			path   string
			body   map[string]any
		}
		// The handler runs on its own goroutine; hand the request over a channel
		// so the assertions have a happens-before edge rather than reading shared
		// variables unsynchronized.
		capturedCh := make(chan captured, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body := map[string]any{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			capturedCh <- captured{method: r.Method, path: r.URL.Path, body: body}
			// The client requires this header when it sent expected_answered_at;
			// without it the receipt reads as unconfirmed and the helper refuses.
			w.Header().Set(pkg.ConditionalReceiptHeader, pkg.ConditionalReceiptHonored)
			w.WriteHeader(http.StatusOK)
		}))
		DeferCleanup(server.Close)

		client := newHTTPStoreClient(server.URL, "", httpTimeout)
		expected := libtime.NewCurrentDateTime().Now()
		err := client.RecordAttempt(
			context.Background(),
			pkg.ItemID(testItemID),
			consumedCarrier,
			pkg.DeliveredOutcome,
			"approved",
			"asker-1",
			"executor-1",
			&expected,
		)
		Expect(err).NotTo(HaveOccurred())
		got := <-capturedCh
		Expect(got.method).To(Equal(http.MethodPost))
		Expect(got.path).To(Equal("/api/1.0/attention/" + testItemID + "/attempt"))
		Expect(got.body).To(HaveKeyWithValue("carrier", consumedCarrier))
		Expect(got.body).To(HaveKeyWithValue("outcome", string(pkg.DeliveredOutcome)))
		// The wire body carries the asker and the executor as separate fields.
		Expect(got.body).To(HaveKeyWithValue("target_session", "asker-1"))
		Expect(got.body).To(HaveKeyWithValue("executed_by", "executor-1"))
		Expect(got.body).To(HaveKey("expected_answered_at"))
	})
})
