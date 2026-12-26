// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

const testSessionID = "11111111-1111-4111-8111-111111111111"

// recordedAttempt is one RecordAttempt the fake client saw.
type recordedAttempt struct {
	itemID             pkg.ItemID
	carrier            string
	outcome            pkg.DeliveryOutcome
	reason             string
	targetSession      string
	expectedAnsweredAt *libtime.DateTime
}

// fakeClient serves items from per-call functions and records attempts.
type fakeClient struct {
	mu        sync.Mutex
	listFn    func(call int) pkg.Items
	listErr   error
	getFn     func(call int, itemID pkg.ItemID) (*pkg.Item, error)
	getErr    error
	lastItems pkg.Items
	attempts  []recordedAttempt
	calls     int
	getCalls  int
}

func (c *fakeClient) List(_ context.Context) (pkg.Items, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.listErr != nil {
		return nil, c.listErr
	}
	if c.listFn == nil {
		return nil, nil
	}
	c.lastItems = c.listFn(c.calls)
	return c.lastItems, nil
}

func (c *fakeClient) Get(_ context.Context, itemID pkg.ItemID) (*pkg.Item, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getCalls++
	if c.getErr != nil {
		return nil, c.getErr
	}
	if c.getFn != nil {
		return c.getFn(c.getCalls, itemID)
	}
	for i := range c.lastItems {
		if c.lastItems[i].ItemID == itemID {
			item := c.lastItems[i]
			return &item, nil
		}
	}
	return nil, pkg.ErrItemNotFound
}

func (c *fakeClient) RecordAttempt(
	_ context.Context,
	itemID pkg.ItemID,
	carrier string,
	outcome pkg.DeliveryOutcome,
	reason string,
	targetSession string,
	expectedAnsweredAt *libtime.DateTime,
) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attempts = append(c.attempts, recordedAttempt{
		itemID:             itemID,
		carrier:            carrier,
		outcome:            outcome,
		reason:             reason,
		targetSession:      targetSession,
		expectedAnsweredAt: expectedAnsweredAt,
	})
	return nil
}

func (c *fakeClient) recorded() []recordedAttempt {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]recordedAttempt(nil), c.attempts...)
}

// fakeAttachment reports a scripted attachment state per call.
type fakeAttachment struct {
	mu       sync.Mutex
	attached bool
	dtach    bool
	// attachAfter switches attached to true once this many Attached calls ran.
	attachAfter int
	calls       int
}

func (a *fakeAttachment) Attached(_ context.Context, _ string) (bool, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	if a.attachAfter > 0 && a.calls >= a.attachAfter {
		return true, true
	}
	return a.attached, a.dtach
}

// fakeLiveness reports a scripted liveness per call.
type fakeLiveness struct {
	mu    sync.Mutex
	alive bool
	dieAt int
	calls int
}

func (l *fakeLiveness) Alive(_ context.Context, _ string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	if l.dieAt > 0 && l.calls >= l.dieAt {
		return false
	}
	return l.alive
}

// questionPayload builds the PermissionRequest stdin payload.
func questionPayload(toolName, question string, options []string, multi bool) string {
	opts := make([]map[string]string, 0, len(options))
	for _, o := range options {
		opts = append(opts, map[string]string{"label": o, "description": o})
	}
	payload := map[string]any{
		"session_id": testSessionID,
		"tool_name":  toolName,
		"tool_input": map[string]any{
			"questions": []map[string]any{{
				"question":    question,
				"header":      "Header",
				"options":     opts,
				"multiSelect": multi,
			}},
		},
	}
	raw, err := json.Marshal(payload)
	Expect(err).ToNot(HaveOccurred())
	return string(raw)
}

// card builds a question card for the test session.
func card(question string, options []string, multi bool) pkg.Item {
	opts := make(pkg.AnswerOptions, 0, len(options))
	for _, o := range options {
		opts = append(opts, pkg.AnswerOption{Label: o})
	}
	created := libtime.DateTime(time.Now())
	item := pkg.Item{
		ItemID:          pkg.ItemID("card-1"),
		ProducerID:      pkg.ProducerID(testSessionID),
		AnswerMechanism: pkg.MessageAnswerMechanism,
		ProvenanceClass: pkg.HookProvenanceClass,
		AskTool:         pkg.AskUserQuestionTool,
		Payload:         pkg.Payload(question),
		Options:         opts,
		CreatedAt:       created,
		State:           pkg.OpenState,
	}
	if multi {
		item.AnswerCardinality = pkg.MultipleAnswerCardinality
	}
	return item
}

// answeredOption marks a card answered with an option pick.
func answeredOption(item pkg.Item, values ...string) pkg.Item {
	at := libtime.DateTime(time.Now())
	item.AnsweredAt = &at
	if len(values) == 1 {
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: values[0]}
		return item
	}
	item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Values: values}
	return item
}

// baseOpts builds hookOptions with fast timings.
func baseOpts(
	client storeClient,
	attachment attachmentChecker,
	liveness livenessChecker,
) hookOptions {
	return hookOptions{
		Stdin: strings.NewReader(
			questionPayload(
				pkg.AskUserQuestionTool,
				"Pick a color?",
				[]string{"red", "green"},
				false,
			),
		),
		Stdout:           &bytes.Buffer{},
		Stderr:           &bytes.Buffer{},
		Getenv:           func(string) string { return "" },
		Client:           client,
		Attachment:       attachment,
		Liveness:         liveness,
		Now:              time.Now,
		Deadline:         100 * time.Millisecond,
		ResolveGrace:     20 * time.Millisecond,
		PollInterval:     time.Millisecond,
		BoardCallTimeout: 5 * time.Millisecond,
		BoardFailLimit:   50 * time.Millisecond,
		StallLimit:       200 * time.Millisecond,
		Exit:             func(int) {},
	}
}

func runHook(opts hookOptions) (string, []recordedAttempt) {
	Expect(run(context.Background(), opts)).To(Succeed())
	out := ""
	if buf, ok := opts.Stdout.(*bytes.Buffer); ok {
		out = buf.String()
	}
	client, _ := opts.Client.(*fakeClient)
	if client == nil {
		return out, nil
	}
	return out, client.recorded()
}

var _ = Describe("menu-answer-hook", func() {
	var attachment *fakeAttachment
	var liveness *fakeLiveness

	BeforeEach(func() {
		attachment = &fakeAttachment{dtach: true}
		liveness = &fakeLiveness{alive: true}
	})

	It("delivers a single-select board pick through updatedInput", func() {
		open := card("Pick a color?", []string{"red", "green"}, false)
		answered := answeredOption(open, "green")
		client := &fakeClient{
			listFn: func(call int) pkg.Items {
				if call <= 1 {
					return pkg.Items{open}
				}
				return pkg.Items{answered}
			},
			getFn: func(int, pkg.ItemID) (*pkg.Item, error) { return &answered, nil },
		}
		opts := baseOpts(client, attachment, liveness)
		out, attempts := runHook(opts)

		Expect(out).To(ContainSubstring(`"hookEventName":"PermissionRequest"`))
		Expect(out).To(ContainSubstring(`"behavior":"allow"`))
		var decoded struct {
			HookSpecificOutput struct {
				Decision struct {
					Behavior     string `json:"behavior"`
					UpdatedInput struct {
						Questions json.RawMessage   `json:"questions"`
						Answers   map[string]string `json:"answers"`
					} `json:"updatedInput"`
				} `json:"decision"`
			} `json:"hookSpecificOutput"`
		}
		Expect(json.Unmarshal([]byte(out), &decoded)).To(Succeed())
		Expect(decoded.HookSpecificOutput.Decision.UpdatedInput.Answers).To(
			Equal(map[string]string{"Pick a color?": "green"}),
		)
		Expect(string(decoded.HookSpecificOutput.Decision.UpdatedInput.Questions)).
			To(ContainSubstring("Pick a color?"))
		Expect(attempts).To(HaveLen(1))
		Expect(attempts[0].carrier).To(Equal(attemptCarrier))
		Expect(attempts[0].outcome).To(Equal(pkg.DeliveredOutcome))
		Expect(attempts[0].targetSession).To(Equal(testSessionID))
		Expect(attempts[0].expectedAnsweredAt).NotTo(BeNil())
		Expect(
			attempts[0].expectedAnsweredAt.Time().Equal(answered.AnsweredAt.Time()),
		).To(BeTrue())
	})

	It("delivers a multi-select board pick as comma-joined labels", func() {
		payload := questionPayload(
			pkg.AskUserQuestionTool,
			"Pick colors?",
			[]string{"red", "green", "blue"},
			true,
		)
		open := card("Pick colors?", []string{"red", "green", "blue"}, true)
		answered := answeredOption(open, "red", "blue")
		client := &fakeClient{
			listFn: func(call int) pkg.Items {
				if call <= 1 {
					return pkg.Items{open}
				}
				return pkg.Items{answered}
			},
			getFn: func(int, pkg.ItemID) (*pkg.Item, error) { return &answered, nil },
		}
		opts := baseOpts(client, attachment, liveness)
		opts.Stdin = strings.NewReader(payload)
		out, attempts := runHook(opts)

		Expect(out).To(ContainSubstring(`"answers":{"Pick colors?":"red, blue"}`))
		Expect(attempts).To(HaveLen(1))
		Expect(attempts[0].outcome).To(Equal(pkg.DeliveredOutcome))
	})

	It(
		"maps a board label with the stripped recommendation marker back to the asked label",
		func() {
			payload := questionPayload(
				pkg.AskUserQuestionTool,
				"Which?",
				[]string{"Defer (Recommended)", "Now"},
				false,
			)
			open := card("Which?", []string{"Defer", "Now"}, false)
			answered := answeredOption(open, "Defer")
			client := &fakeClient{
				listFn: func(call int) pkg.Items {
					if call <= 1 {
						return pkg.Items{open}
					}
					return pkg.Items{answered}
				},
				getFn: func(int, pkg.ItemID) (*pkg.Item, error) { return &answered, nil },
			}
			opts := baseOpts(client, attachment, liveness)
			opts.Stdin = strings.NewReader(payload)
			out, _ := runHook(opts)

			Expect(out).To(ContainSubstring(`"answers":{"Which?":"Defer (Recommended)"}`))
		},
	)

	It("exits 0 without output when a client is attached", func() {
		attachment.attached = true
		client := &fakeClient{
			listFn: func(int) pkg.Items { return pkg.Items{card("Pick a color?", []string{"red", "green"}, false)} },
		}
		opts := baseOpts(client, attachment, liveness)
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(BeEmpty())
		Expect(client.calls).To(Equal(0))
	})

	It("exits 0 without output when the session is not under dtach", func() {
		attachment.dtach = false
		client := &fakeClient{}
		opts := baseOpts(client, attachment, liveness)
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(BeEmpty())
		Expect(client.calls).To(Equal(0))
	})

	It("exits at once when a client attaches while the hook waits", func() {
		attachment.attachAfter = 3
		client := &fakeClient{}
		opts := baseOpts(client, attachment, liveness)
		opts.ResolveGrace = time.Second
		opts.PollInterval = 2 * time.Millisecond
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(BeEmpty())
		Expect(client.calls).To(BeNumerically("<", 20))
	})

	It("exits at once without output when the board is unreachable", func() {
		client := &fakeClient{listErr: errors.New("connection refused")}
		opts := baseOpts(client, attachment, liveness)
		opts.ResolveGrace = time.Second
		opts.PollInterval = 2 * time.Millisecond
		start := time.Now()
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(BeEmpty())
		Expect(client.calls).To(Equal(1))
		Expect(time.Since(start)).To(BeNumerically("<", 200*time.Millisecond))
	})

	It("exits on the watchdog bound when a board call hangs, writing no partial output", func() {
		unblock := make(chan struct{})
		exited := make(chan int, 1)
		client := &fakeClient{}
		client.listFn = func(int) pkg.Items {
			<-unblock
			return nil
		}
		opts := baseOpts(client, attachment, liveness)
		opts.ResolveGrace = time.Second
		opts.PollInterval = 2 * time.Millisecond
		opts.BoardCallTimeout = time.Hour
		opts.BoardFailLimit = time.Hour
		opts.StallLimit = 30 * time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		opts.Exit = func(code int) {
			exited <- code
			cancel()
			close(unblock)
		}
		start := time.Now()
		Expect(run(ctx, opts)).To(Succeed())
		stdout, ok := opts.Stdout.(*bytes.Buffer)
		Expect(ok).To(BeTrue())
		out := stdout.String()
		attempts := client.recorded()

		Expect(<-exited).To(Equal(0))
		Expect(time.Since(start)).To(BeNumerically("<", time.Second))
		Expect(out).To(BeEmpty(), "the watchdog must never leave partial output")
		Expect(attempts).To(BeEmpty())
	})

	It("abandons when the board accepts but never answers within the call limit", func() {
		client := &fakeClient{}
		client.listFn = func(int) pkg.Items {
			return nil
		}
		// The fake ignores the call context, so a hanging list is simulated by
		// the per-call timeout on the real client; here the watchdog bound is the
		// backstop tested above. This spec pins the fail-open result shape.
		opts := baseOpts(client, attachment, liveness)
		opts.ResolveGrace = 5 * time.Millisecond
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(BeEmpty())
	})

	It("exits at once when the session exits while the hook waits", func() {
		liveness.dieAt = 3
		client := &fakeClient{}
		opts := baseOpts(client, attachment, liveness)
		opts.ResolveGrace = time.Second
		opts.PollInterval = 2 * time.Millisecond
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(BeEmpty())
		Expect(client.calls).To(BeNumerically("<", 20))
	})

	It("never answers a permission card (mechanism rule unchanged)", func() {
		permission := card("Pick a color?", []string{"red", "green"}, false)
		permission.AnswerMechanism = pkg.PermissionAnswerMechanism
		permission.Decision = pkg.AllowDecision
		client := &fakeClient{listFn: func(int) pkg.Items { return pkg.Items{permission} }}
		opts := baseOpts(client, attachment, liveness)
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(BeEmpty())
	})

	It("ignores a non-AskUserQuestion PermissionRequest", func() {
		client := &fakeClient{}
		opts := baseOpts(client, attachment, liveness)
		opts.Stdin = strings.NewReader(
			questionPayload("Bash", "Pick a color?", []string{"red", "green"}, false),
		)
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(BeEmpty())
		Expect(client.calls).To(Equal(0))
	})

	It("refuses a card whose question differs from the tool call", func() {
		other := card("Different question?", []string{"red", "green"}, false)
		answered := answeredOption(other, "green")
		client := &fakeClient{listFn: func(int) pkg.Items { return pkg.Items{answered} }}
		opts := baseOpts(client, attachment, liveness)
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(BeEmpty())
	})

	It("refuses a card whose option set differs from the tool call", func() {
		other := card("Pick a color?", []string{"red", "green", "blue"}, false)
		answered := answeredOption(other, "green")
		client := &fakeClient{listFn: func(int) pkg.Items { return pkg.Items{answered} }}
		opts := baseOpts(client, attachment, liveness)
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(BeEmpty())
	})

	It("records a refusal when the answer names no option of the question", func() {
		open := card("Pick a color?", []string{"red", "green"}, false)
		answered := answeredOption(open, "purple")
		client := &fakeClient{
			listFn: func(call int) pkg.Items {
				if call <= 1 {
					return pkg.Items{open}
				}
				return pkg.Items{answered}
			},
			getFn: func(int, pkg.ItemID) (*pkg.Item, error) { return &answered, nil },
		}
		opts := baseOpts(client, attachment, liveness)
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(HaveLen(1))
		Expect(attempts[0].outcome).To(Equal(pkg.FailedOutcome))
		Expect(attempts[0].reason).To(ContainSubstring("purple"))
		Expect(attempts[0].targetSession).To(Equal(testSessionID))
	})

	It("ends the wait at once when the card closes and leaves the list", func() {
		open := card("Pick a color?", []string{"red", "green"}, false)
		closed := open
		closed.State = pkg.ClosedState
		client := &fakeClient{
			listFn: func(call int) pkg.Items {
				if call <= 1 {
					return pkg.Items{open}
				}
				return nil
			},
			getFn: func(int, pkg.ItemID) (*pkg.Item, error) { return &closed, nil },
		}
		opts := baseOpts(client, attachment, liveness)
		opts.Deadline = 5 * time.Second
		start := time.Now()
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(BeEmpty())
		Expect(time.Since(start)).To(BeNumerically("<", time.Second))
		Expect(client.getCalls).To(BeNumerically("<", 10))
	})

	It("ends the wait at once when a hidden answer vanishes from the list", func() {
		open := card("Pick a color?", []string{"red", "green"}, false)
		hidden := open
		at := libtime.DateTime(time.Now())
		hidden.AnsweredAt = &at
		hidden.State = pkg.AnsweredState
		hidden.Answer = &pkg.Answer{Kind: pkg.HiddenAnswerKind}
		client := &fakeClient{
			listFn: func(call int) pkg.Items {
				if call <= 1 {
					return pkg.Items{open}
				}
				return nil
			},
			getFn: func(int, pkg.ItemID) (*pkg.Item, error) { return &hidden, nil },
		}
		opts := baseOpts(client, attachment, liveness)
		opts.Deadline = 5 * time.Second
		start := time.Now()
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(BeEmpty())
		Expect(time.Since(start)).To(BeNumerically("<", time.Second))
		Expect(client.getCalls).To(BeNumerically("<", 10))
	})

	It("ends the wait at once when the card is gone from the store", func() {
		open := card("Pick a color?", []string{"red", "green"}, false)
		client := &fakeClient{
			listFn: func(call int) pkg.Items {
				if call <= 1 {
					return pkg.Items{open}
				}
				return nil
			},
			getFn: func(int, pkg.ItemID) (*pkg.Item, error) { return nil, pkg.ErrItemNotFound },
		}
		opts := baseOpts(client, attachment, liveness)
		opts.Deadline = 5 * time.Second
		start := time.Now()
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(BeEmpty())
		Expect(time.Since(start)).To(BeNumerically("<", time.Second))
	})

	It("bounds the wait deadline from the invocation start, not from card resolution", func() {
		open := card("Pick a color?", []string{"red", "green"}, false)
		client := &fakeClient{
			listFn: func(int) pkg.Items { return pkg.Items{open} },
			getFn:  func(int, pkg.ItemID) (*pkg.Item, error) { return &open, nil },
		}
		opts := baseOpts(client, attachment, liveness)
		opts.Deadline = 50 * time.Millisecond
		opts.ResolveGrace = 2 * time.Second
		watchdog := newStallWatchdog(opts.StallLimit, opts.Exit)
		watchdog.start()
		defer watchdog.stop()
		start := time.Now()
		result := waitForAnswer(
			context.Background(),
			opts,
			hookInput{SessionID: testSessionID, Questions: []hookQuestion{{
				Question: "Pick a color?",
				Options:  []hookOption{{Label: "red"}, {Label: "green"}},
			}}},
			&open,
			start.Add(-opts.Deadline),
			watchdog,
		)

		Expect(result.kind).To(Equal(resultAbandon))
		Expect(time.Since(start)).To(BeNumerically("<", 500*time.Millisecond))
	})

	It("exits 0 without output when the wait bound expires", func() {
		open := card("Pick a color?", []string{"red", "green"}, false)
		client := &fakeClient{listFn: func(int) pkg.Items { return pkg.Items{open} }}
		opts := baseOpts(client, attachment, liveness)
		opts.Deadline = 5 * time.Millisecond
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(BeEmpty())
	})

	It("writes a deny decision for a skip answer", func() {
		open := card("Pick a color?", []string{"red", "green"}, false)
		answered := open
		at := libtime.DateTime(time.Now())
		answered.AnsweredAt = &at
		answered.Answer = &pkg.Answer{Kind: pkg.SkipAnswerKind}
		client := &fakeClient{
			listFn: func(call int) pkg.Items {
				if call <= 1 {
					return pkg.Items{open}
				}
				return pkg.Items{answered}
			},
			getFn: func(int, pkg.ItemID) (*pkg.Item, error) { return &answered, nil },
		}
		opts := baseOpts(client, attachment, liveness)
		out, attempts := runHook(opts)

		Expect(out).To(ContainSubstring(`"behavior":"deny"`))
		Expect(attempts).To(BeEmpty())
	})

	It("delivers a free-text answer through updatedInput", func() {
		open := card("Pick a color?", []string{"red", "green"}, false)
		answered := open
		at := libtime.DateTime(time.Now())
		answered.AnsweredAt = &at
		answered.Answer = &pkg.Answer{Kind: pkg.TextAnswerKind, Value: "teal"}
		client := &fakeClient{
			listFn: func(call int) pkg.Items {
				if call <= 1 {
					return pkg.Items{open}
				}
				return pkg.Items{answered}
			},
			getFn: func(int, pkg.ItemID) (*pkg.Item, error) { return &answered, nil },
		}
		opts := baseOpts(client, attachment, liveness)
		out, _ := runHook(opts)

		Expect(out).To(ContainSubstring(`"answers":{"Pick a color?":"teal"}`))
	})

	It("exits 0 without output for a multi-question wizard", func() {
		client := &fakeClient{}
		opts := baseOpts(client, attachment, liveness)
		opts.Stdin = strings.NewReader(
			`{"session_id":"` + testSessionID + `","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"A?","options":[{"label":"x"}]},{"question":"B?","options":[{"label":"y"}]}]}}`,
		)
		out, attempts := runHook(opts)

		Expect(out).To(BeEmpty())
		Expect(attempts).To(BeEmpty())
		Expect(client.calls).To(Equal(0))
	})
})
