// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net/http"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
)

// NewAttentionAnswerHandler creates an HTTP handler that applies open ->
// answered as an atomic compare-and-set.
//
// Exactly one of two concurrent answers transitions the item. The loser gets
// HTTP 409 with code ALREADY_ANSWERED and must read the item back and report it
// as already answered — it must not retry, and it must not route its own answer
// anyway, which would reinstate the duplicate the guard exists to prevent.
func NewAttentionAnswerHandler(store pkg.AttentionStore) http.Handler {
	return NewAttentionAnswerHandlerWithObserver(store, nil, nil, nil)
}

// NewAttentionAnswerHandlerWithObserver creates the answer handler with an
// answerer observer attached.
//
// The observer is consulted with a single non-blocking send and nothing else:
// verification and logging happen on the observer's own worker, so a slow
// registry, a blocking log sink or a panicking verifier cannot change which
// answer wins the compare-and-set. A nil observer is the historical behaviour
// and is what the transition tests use.
//
// refusals counts the answers enforcement refused. A nil counter is legal — a
// spec that only reads the response does not need one — and a refusal is never
// dropped for want of it: the log line is written either way.
func NewAttentionAnswerHandlerWithObserver(
	store pkg.AttentionStore,
	observer *AnswererObserver,
	enforcement AnswererVerifier,
	refusals pkg.AnswerRefusalCounter,
) http.Handler {
	return NewAttentionAnswerHandlerWithRefusals(store, observer, enforcement, refusals, nil)
}

// NewAttentionAnswerHandlerWithRefusals creates the answer handler with both
// refusal sinks injectable: the counter and the line.
//
// A nil refusalsLog falls back to the glog sink, which is what the process
// uses. The port exists so a spec can assert what the line says — the refusal's
// content is a criterion, and glog's files are not readable from a spec.
func NewAttentionAnswerHandlerWithRefusals(
	store pkg.AttentionStore,
	observer *AnswererObserver,
	enforcement AnswererVerifier,
	refusals pkg.AnswerRefusalCounter,
	refusalsLog RefusalLogger,
) http.Handler {
	if refusalsLog == nil {
		refusalsLog = NewGlogRefusalLogger()
	}
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				return handleAttentionAnswer(
					ctx, resp, req, store, observer, enforcement, refusals, refusalsLog,
				)
			},
		),
	)
}

func handleAttentionAnswer(
	ctx context.Context,
	resp http.ResponseWriter,
	req *http.Request,
	store pkg.AttentionStore,
	observer *AnswererObserver,
	enforcement AnswererVerifier,
	refusals pkg.AnswerRefusalCounter,
	refusalsLog RefusalLogger,
) error {
	itemID := pkg.ItemID(mux.Vars(req)["itemID"])
	if itemID == "" {
		return libhttp.WrapWithCode(
			errors.New(ctx, "itemID is empty"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
		)
	}
	var request struct {
		AnsweredBy string `json:"answered_by"`
		// ResolvedBy is the session that resolved the item, as distinct from
		// AnsweredBy, the arm that carried the answer. Optional: an omitted
		// value stores an item with no resolver recorded, which is what every
		// item answered before this field existed reads as.
		ResolvedBy string `json:"resolved_by"`
		// InvocationID is the hook invocation the operator saw when they clicked,
		// and it is what binds a delayed click to the prompt it was made on.
		// Optional, and mutually consistent with ResolvedBy: the store derives
		// `invocation:<id>` from it and refuses the answer when that invocation no
		// longer holds the card, so a click queued for one prompt can never release
		// its replacement.
		InvocationID string `json:"invocation_id"`
		// Decision is what the answer decided — allow or deny — and it is
		// distinct from AnsweredBy for the same reason ResolvedBy is: an arm
		// supplies an allow and a deny alike, so the arm cannot say what was
		// decided. Optional: an omitted value stores an item with no verdict
		// recorded, which is what a message- or ack-class item reads as, and
		// what every item answered before this field existed reads as.
		Decision pkg.Decision `json:"decision"`
		// Answer is what the operator actually said on a message item — the
		// chosen option's label, a skip, or free text. Distinct from Decision
		// for the same reason Decision is distinct from AnsweredBy: a chosen
		// label is not a verdict. Optional: an omitted value stores an item with
		// no answer content recorded, which is what a permission- or ack-class
		// item reads as, and what every item answered before this field existed
		// reads as.
		Answer *pkg.Answer `json:"answer"`
		// Answers is the same content for an item carrying `questions` — one
		// entry per tab, each naming the question it answers. It is distinct from
		// Answer rather than a replacement for it, so a single-question item's
		// wire shape is unchanged. Optional: an omitted value stores an item with
		// no per-question content recorded. It is mutually exclusive with Answer,
		// and a call carrying both is rejected rather than resolved by convention.
		Answers pkg.Answers `json:"answers"`
		// Automation is the page's own navigator.webdriver reading, and it is the
		// only member of the answered client the body may carry: user_agent and
		// remote_addr are read from the request itself, so a body carrying either
		// has nowhere to land and is ignored rather than honoured.
		//
		// It is a pointer so an omitted hint is absent rather than a positive
		// claim that the client was not automated — the distinction the field
		// exists to keep. Optional: an omitted value stores a client record with
		// no automation reading, which is what a client that cannot read it
		// reports.
		Automation *bool `json:"automation"`
		// RequestID is the permission gate the answer settled — the wrapper's own
		// request id, distinct from this item's id. Optional: an omitted value
		// stores an item with no gate recorded, which is what every item answered
		// before this field existed reads as.
		RequestID string `json:"request_id"`
		// Policy is the rule that decided the answer, named by the arm that
		// applied it. Optional for the same reason, and recorded rather than
		// derived: the store cannot know which rule an arm consulted, and a
		// derived value would read as a decision the arm never made.
		Policy string `json:"policy"`
	}
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "decode request failed"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
			map[string]any{"reason": "request body is not valid JSON"},
		)
	}
	if err := validateAnswerRequest(ctx, request.Decision, request.Answer, request.Answers); err != nil {
		return err
	}
	// Hand the observation off and do not wait for it. A single non-blocking
	// send: the queue is bounded and a full queue drops the audit line rather
	// than delaying the settlement below.
	presented := Presented{
		BoardToken:   req.Header.Get(BoardTokenHeader),
		Declared:     request.AnsweredBy,
		ResolvedBy:   request.ResolvedBy,
		ChildSession: req.Header.Get(ChildSessionHeader),
		ChildToken:   req.Header.Get(ChildTokenHeader),
	}
	// The recorded client is built here, once, because two callers need it: the
	// refusal line (which must name it) and the stored answer (which records it).
	// Building it twice from the same request would be two reads of one fact.
	client := answeredClientFromRequest(req, request.Automation)
	// Enforcement runs ON the request path, unlike observation: a refusal has to
	// happen before the transition, or the card has already settled. It is off
	// unless a separate switch turned it on — the shipped observation flag keeps
	// meaning observe, so an upgrade never silently starts refusing.
	proved, err := deriveAndEnforce(
		ctx, enforcement, presented, itemID, store, refusals, refusalsLog, client,
	)
	if err != nil {
		return err
	}
	observer.Observe(itemID, presented)
	// answered_by is the ARM, and under enforcement the only arm stored is one a
	// check proved. A body's declaration is evidence, never the record: the
	// operator channel stores `operator` even though the page declares
	// `attention-board`, and a refused answer stores nothing at all.
	answeredBy := request.AnsweredBy
	if proved != nil && proved.Outcome == AnswererVerified {
		answeredBy = proved.Arm
	}
	resolvedBy, err := answerResolver(ctx, request.ResolvedBy, request.InvocationID)
	if err != nil {
		return err
	}
	item, err := store.Answer(
		ctx,
		itemID,
		answeredBy,
		resolvedBy,
		request.Decision,
		request.Answer,
		request.Answers,
		// Composed here rather than accepted from the body: the two derived
		// members come from the request itself, and only the automation hint
		// comes from what the page posted. Built above, once, so the refusal line
		// and the stored record cannot disagree about who the client was.
		client,
		// The route lands WITH the transition, never beside it — the whole point
		// of carrying it through Answer rather than through a field-write route.
		pkg.AnswerRoute{RequestID: request.RequestID, Policy: request.Policy},
	)
	if err != nil {
		return wrapAnswerError(ctx, err, itemID, store)
	}
	if err := libhttp.SendJSONResponse(ctx, resp, item, http.StatusOK); err != nil {
		return errors.Wrap(ctx, err, "send response failed")
	}
	return nil
}

// answerResolver folds the body's two identity members into the one resolver
// the store records.
//
// The board sends `invocation_id` — the invocation it was showing when the
// operator clicked — and the store then binds the answer to that invocation or
// refuses it. An arm that already knows the full resolver sends `resolved_by`
// instead. A body carrying both must have them agree: a disagreement is a
// caller bug, and resolving it by convention would pick a binding the caller did
// not ask for.
func answerResolver(ctx context.Context, resolvedBy, invocationID string) (string, error) {
	derived := ""
	if invocationID != "" {
		derived = pkg.InvocationResolverPrefix + invocationID
	}
	switch {
	case resolvedBy == "":
		return derived, nil
	case derived == "" || derived == resolvedBy:
		return resolvedBy, nil
	default:
		return "", libhttp.WrapWithDetails(
			errors.New(
				ctx,
				fmt.Sprintf(
					"resolved_by %q and invocation_id %q name different invocations",
					resolvedBy,
					invocationID,
				),
			),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
			map[string]any{"resolved_by": resolvedBy},
		)
	}
}

// validateAnswerRequest rejects a decision or an answer the schema's rules do
// not allow, before the store is touched — the same shape validatePushRequest
// uses.
//
// It checks the decision and the answer alone. answered_by and resolved_by are
// free-form declarations with no value domain, while decision and answer are
// closed vocabularies whose whole purpose is membership, so they are the fields
// here that can be wrong in a way the store could not notice. An OMITTED
// decision or answer is deliberately not rejected: the schema declines to add
// those rules, so an empty value stores an item with nothing recorded. Only a
// present-and-wrong value fails.
// deriveAndEnforce derives the answerer's identity once and, when enforcement is
// on, refuses an answer that must be proved and is not.
//
// The identity is returned so the caller stores the arm the check proved rather
// than the body's declaration. Deriving it twice could disagree: the session
// registry is live state, so a session that ends between the two reads would be
// refused by one and recorded by the other.
//
// A nil enforcement is the observe-only build and does no work at all.
func deriveAndEnforce(
	ctx context.Context,
	enforcement AnswererVerifier,
	presented Presented,
	itemID pkg.ItemID,
	store pkg.AttentionStore,
	refusals pkg.AnswerRefusalCounter,
	refusalsLog RefusalLogger,
	client *pkg.AnsweredClient,
) (*AnswererIdentity, error) {
	if enforcement == nil {
		return nil, nil
	}
	identity := enforcement.VerifyValues(presented)
	if err := refuseUnverified(
		ctx, identity, presented, itemID, store, refusals, refusalsLog, client,
	); err != nil {
		return nil, err
	}
	return &identity, nil
}

// refuseUnverified refuses an answer whose identity the controller could not
// prove, when it is one that must be proven: a declared operator arm, an answer
// to an operator-tier card, or an answer to a manager-tier card.
//
// It refuses only those classes on purpose. A worker answering a routine card has
// no operator identity to prove and must keep working — refusing every unverified
// answer would take the board down for the callers release 2 has not moved yet,
// which is the outage this whole rollout exists to avoid.
//
// The manager-tier class is the second half of the same rule: an approve card
// the classifier routed to a manager was routed there BECAUSE the command is not
// the operator's, so an answer that settles it must name a session the
// controller can prove is live. Without this the manager tier was a routing
// decision with no verification behind it.
func refuseUnverified(
	ctx context.Context,
	identity AnswererIdentity,
	presented Presented,
	itemID pkg.ItemID,
	store pkg.AttentionStore,
	refusals pkg.AnswerRefusalCounter,
	refusalsLog RefusalLogger,
	client *pkg.AnsweredClient,
) error {
	if identity.Outcome == AnswererVerified {
		return nil
	}
	operatorCard := false
	managerCard := false
	if item, err := store.Get(ctx, itemID); err == nil {
		operatorCard = pkg.AnswerTargetsOperator(item)
		managerCard = pkg.AnswerTargetsManager(item)
	}
	if !pkg.IsOperatorArm(presented.Declared) && !operatorCard && !managerCard {
		return nil
	}
	// ⚠️ The line names the recorded client as well as the item, the declared arm
	// and the reason: "who tried" is the whole question a refusal raises, and the
	// client is the one part of it the request cannot be trusted to have written
	// for us (RemoteAddr is server-read). A refusal that omits it leaves a reader
	// unable to tell a script from a stale browser tab.
	entry := RefusalEntry{
		ItemID:   itemID,
		Declared: presented.Declared,
		Outcome:  identity.Outcome,
		Reason:   identity.Reason,
	}
	if client != nil {
		entry.UserAgent = client.UserAgent
		entry.RemoteAddr = client.RemoteAddr
	}
	refusalsLog.Refused(entry)
	// The counter is evidence the refusal happened, never a reason to refuse:
	// a nil sink is legal and a counter failure must not turn a 403 into a 500.
	if refusals != nil {
		refusals.AnswerRefusedTotalCounterInc("answer", identity.Outcome.String(), "enforce")
	}
	// ⚠️ 401 and 403 are different failures with different fixes. A request that
	// carried NO evidence at all is unauthenticated — the fix is to present the
	// channel. One that carried evidence which did not authorize the declared arm
	// is forbidden — the fix is to stop claiming that arm. Collapsing both into
	// 403 tells a caller with no credential to re-examine a credential it never
	// sent.
	status, code, message := http.StatusForbidden, libhttp.ErrorCodeForbidden,
		"the answerer's identity could not be verified"
	if !presentedCredential(presented) {
		status, code, message = http.StatusUnauthorized, libhttp.ErrorCodeUnauthorized,
			"the answerer presented no identity"
	}
	return libhttp.WrapWithDetails(
		errors.New(ctx, message),
		code,
		status,
		map[string]any{
			"item_id": itemID.String(),
			"outcome": identity.Outcome.String(),
			"reason":  identity.Reason,
		},
	)
}

// presentedCredential reports whether the request carried any evidence of who
// sent it. An operator arm with no board token, no child pair and no
// resolved_by presented nothing at all.
func presentedCredential(presented Presented) bool {
	return presented.BoardToken != "" || presented.ChildToken != "" || presented.ResolvedBy != ""
}

func validateAnswerRequest(
	ctx context.Context,
	decision pkg.Decision,
	answer *pkg.Answer,
	answers pkg.Answers,
) error {
	if err := decision.Validate(ctx); err != nil {
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "validate answer request failed"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
			map[string]any{"decision": decision.String()},
		)
	}
	if answer != nil {
		if err := answer.Validate(ctx); err != nil {
			return libhttp.WrapWithDetails(
				errors.Wrap(ctx, err, "validate answer request failed"),
				libhttp.ErrorCodeValidation,
				http.StatusBadRequest,
				map[string]any{"answer_kind": answer.Kind.String()},
			)
		}
	}
	if len(answers) > 0 {
		if err := answers.Validate(ctx); err != nil {
			return libhttp.WrapWithDetails(
				errors.Wrap(ctx, err, "validate answer request failed"),
				libhttp.ErrorCodeValidation,
				http.StatusBadRequest,
				map[string]any{"answers": len(answers)},
			)
		}
	}
	return nil
}

// wrapQuestionEndedAnswerError maps an answer refused because its question
// already ended. The store closed the card failed_closed and recorded the
// refused attempt; the response names the close reason so the board can tell
// the operator the click was not delivered.
func wrapQuestionEndedAnswerError(ctx context.Context, err error, itemID pkg.ItemID) error {
	reason := ""
	var endedErr *pkg.QuestionEndedError
	if stderrors.As(err, &endedErr) {
		reason = endedErr.Reason.String()
	}
	return libhttp.WrapWithDetails(
		errors.Wrap(ctx, err, "answer failed"),
		pkg.ErrorCodeQuestionEnded,
		http.StatusConflict,
		map[string]any{
			"item_id":      itemID.String(),
			"reason":       reason,
			"close_reason": reason,
		},
	)
}

// wrapAnswerError maps the store's four distinct answer failures onto four
// distinct responses, so a caller can tell a lost race from an item that left
// the queue from a missing item from a request the store refused.
func wrapAnswerError(
	ctx context.Context,
	err error,
	itemID pkg.ItemID,
	store pkg.AttentionStore,
) error {
	switch {
	case errors.Is(err, pkg.ErrItemNotFound):
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "answer failed"),
			libhttp.ErrorCodeNotFound,
			http.StatusNotFound,
			map[string]any{"item_id": itemID.String()},
		)
	case errors.Is(err, pkg.ErrAlreadyAnswered):
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "answer failed"),
			pkg.ErrorCodeAlreadyAnswered,
			http.StatusConflict,
			map[string]any{"item_id": itemID.String()},
		)
	case errors.Is(err, pkg.ErrQuestionEnded):
		return wrapQuestionEndedAnswerError(ctx, err, itemID)
	case errors.Is(err, pkg.ErrClaimMismatch):
		// The card is held by a different invocation than the resolver names. A
		// retry with the same body cannot succeed, and recording it would rebind
		// a verdict already given for another prompt — so it is refused, not
		// corrected.
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "answer failed"),
			libhttp.ErrorCodeValidation,
			http.StatusConflict,
			map[string]any{
				"reason":  "answer resolver does not match the live claim",
				"item_id": itemID.String(),
			},
		)
	case errors.Is(err, pkg.ErrNoLiveClaim):
		// A tab card with no live invocation has no channel the board can deliver
		// through: only its pane can release the prompt. Refused rather than
		// recorded, so a stale board tab or a script cannot answer a gate that will
		// never be delivered.
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "answer failed"),
			pkg.ErrorCodeNoLiveClaim,
			http.StatusConflict,
			map[string]any{
				"reason":  "no live invocation: answer in the pane",
				"item_id": itemID.String(),
			},
		)
	case errors.Is(err, pkg.ErrResolverWithoutVerdict):
		// A caller CAN correct this body — send a `decision`, an `answer`, or drop
		// `resolved_by` — so it is ErrorCodeValidation and 400, not a conflict. The
		// rule itself is stated on pkg.ErrResolverWithoutVerdict.
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "answer failed"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
			map[string]any{
				"reason":  "resolved_by carries no decision, answer or answers",
				"item_id": itemID.String(),
			},
		)
	case errors.Is(err, pkg.ErrIllegalTransition):
		return wrapItemClosedError(ctx, err, itemID, store)
	case errors.Is(err, pkg.ErrOperatorTierLowerArm):
		// The card is open and operator-tier; the arm that named itself may not
		// answer it. The fix is to leave it to the operator, not to correct a
		// body — so this is not ErrorCodeValidation.
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "answer failed"),
			pkg.ErrorCodeOperatorTierLowerArm,
			http.StatusConflict,
			map[string]any{"item_id": itemID.String()},
		)
	case errors.Is(err, pkg.ErrManagerTierAnswerGrace):
		// The card is open and held for a manager; an automated arm may not answer
		// it inside the grace window. The fix is to wait (or leave it to the
		// manager), not to correct a body — so this is not ErrorCodeValidation.
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "answer failed"),
			pkg.ErrorCodeManagerTierAnswerGrace,
			http.StatusConflict,
			map[string]any{"item_id": itemID.String()},
		)
	default:
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "answer failed"),
			libhttp.ErrorCodeValidation,
			http.StatusConflict,
			map[string]any{"item_id": itemID.String()},
		)
	}
}

// wrapItemClosedError reports an answer against an item that had already left
// the queue, naming the terminal state and when it happened.
//
// The store's own error carries neither. ErrIllegalTransition says the move is
// not a row of the schema's table — a fact about the table, not about this item
// — so the item is read back for its state and its closed_at. The read cannot
// race the answer that just failed: `closed` is terminal, so nothing can move
// the item again, and the store's Read prunes only open items, so a closed one
// is never removed.
//
// The item id is the only thing read back that the caller already had, and it
// is carried anyway so the details shape matches every other answer failure.
//
// A failed read degrades to the code without a timestamp rather than turning a
// terminal item into a 500. The caller still learns the item has left the
// queue, which is the part it acts on; only the "when" is lost.
func wrapItemClosedError(
	ctx context.Context,
	err error,
	itemID pkg.ItemID,
	store pkg.AttentionStore,
) error {
	details := map[string]any{"item_id": itemID.String()}
	item, getErr := store.Get(ctx, itemID)
	if getErr == nil && item.ClosedAt != nil {
		// ClosedAt is written by the same transition that makes the item
		// unanswerable, so an item that failed this way carries it. It is
		// guarded rather than assumed: an item closed by a path that left it
		// unset would otherwise report a zero time as the moment it left.
		//
		// It rides the message as well as the details, so the line is
		// self-sufficient for a reader who has only the log — the details are
		// for a client that parses, and a bare "left the queue" leaves the
		// question the timestamp answers.
		details["state"] = item.State.String()
		details["closed_at"] = item.ClosedAt.String()
		return libhttp.WrapWithDetails(
			errors.Wrapf(
				ctx,
				err,
				"item %s was already closed at %s and can no longer be answered",
				itemID,
				item.ClosedAt,
			),
			pkg.ErrorCodeItemClosed,
			http.StatusConflict,
			details,
		)
	}
	return libhttp.WrapWithDetails(
		errors.Wrapf(ctx, err, "item %s left the queue before the answer arrived", itemID),
		pkg.ErrorCodeItemClosed,
		http.StatusConflict,
		details,
	)
}
