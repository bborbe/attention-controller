// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"net/http"
	"strings"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
)

// NewRecordBackingMiddleware makes an answer or a hide work on a board card that
// is served from a session record alone.
//
// Such a card has no attention-store item: its id is the record's question id, so
// every store route answers 404 for it. On the operator's first answer or hide
// this middleware creates the store item from the record's open question and hands
// the request on under that item's id. The item carries the question id, so the
// next board read joins it to the record, and a hidden card stays hidden.
//
// ⚠️ Only `answer` and `hide` create an item. `seen` is posted for every card the
// page paints, so including it would mint an item per rendered card rather than
// per operator act.
//
// ⚠️ A permission question is created for `hide` only. Its verdict needs the live
// invocation or the parked request the hook binds, which a record does not carry.
func NewRecordBackingMiddleware(
	store pkg.AttentionStore,
	records pkg.SessionRecordStore,
) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		backing := libhttp.NewJSONErrorHandler(libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				act, _ := recordBackingActOf(req)
				vars := mux.Vars(req)
				itemID, err := backRecordQuestion(
					ctx, store, records, pkg.ItemID(vars["itemID"]), act,
				)
				if err != nil {
					return errors.Wrap(ctx, err, "create item for record question failed")
				}
				if itemID != "" {
					backed := make(map[string]string, len(vars))
					for key, value := range vars {
						backed[key] = value
					}
					backed["itemID"] = itemID.String()
					req = mux.SetURLVars(req, backed)
				}
				next.ServeHTTP(resp, req)
				return nil
			},
		))
		// Every other request, the event stream included, reaches its handler
		// with the original response writer.
		return http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
			if _, ok := recordBackingActOf(req); !ok {
				next.ServeHTTP(resp, req)
				return
			}
			backing.ServeHTTP(resp, req)
		})
	}
}

// recordBackingAct is an operator act that may create a record card's store item,
// named by the last segment of its route.
type recordBackingAct string

const (
	answerRecordBackingAct recordBackingAct = "answer"
	hideRecordBackingAct   recordBackingAct = "hide"
)

// availableRecordBackingActs holds every act the middleware handles.
var availableRecordBackingActs = []recordBackingAct{
	answerRecordBackingAct,
	hideRecordBackingAct,
}

// recordBackingActOf names the operator act a request carries, and reports false
// for every request the middleware leaves alone.
func recordBackingActOf(req *http.Request) (recordBackingAct, bool) {
	if req.Method != http.MethodPost || mux.Vars(req)["itemID"] == "" ||
		!strings.HasPrefix(req.URL.Path, "/api/1.0/attention/") {
		return "", false
	}
	for _, act := range availableRecordBackingActs {
		if strings.HasSuffix(req.URL.Path, "/"+string(act)) {
			return act, true
		}
	}
	return "", false
}

// backRecordQuestion returns the id of the store item standing for the record
// question questionID, creating it when the board holds none. It returns "" when the id
// already names a store item, or names no open operator question; the route then
// runs unchanged and answers for itself.
func backRecordQuestion(
	ctx context.Context,
	store pkg.AttentionStore,
	records pkg.SessionRecordStore,
	questionID pkg.ItemID,
	act recordBackingAct,
) (pkg.ItemID, error) {
	_, err := store.Get(ctx, questionID)
	if err == nil {
		return "", nil
	}
	if !errors.Is(err, pkg.ErrItemNotFound) {
		return "", errors.Wrap(ctx, err, "get item failed")
	}
	record, err := openRecordByQuestion(ctx, records, questionID.String())
	if err != nil {
		return "", err
	}
	if record == nil {
		return "", nil
	}
	if act == answerRecordBackingAct &&
		record.Question.Kind == pkg.PermissionSessionRecordQuestionKind {
		return "", nil
	}
	// The hook's own card may have arrived since the page was painted. Answered
	// items count too: a stale page must get the store's ALREADY_ANSWERED, never
	// a second item whose answer would be delivered again.
	items, err := store.ReadBoard(ctx)
	if err != nil {
		return "", errors.Wrap(ctx, err, "read board items failed")
	}
	for _, item := range items {
		if item.QuestionID == questionID.String() {
			return item.ItemID, nil
		}
	}
	item, err := store.Push(ctx, recordQuestionPushRequest(*record))
	if err != nil {
		return "", errors.Wrap(ctx, err, "push item failed")
	}
	return item.ItemID, nil
}

// openRecordByQuestion returns the record holding questionID open for the
// operator, or nil when there is none.
func openRecordByQuestion(
	ctx context.Context,
	records pkg.SessionRecordStore,
	questionID string,
) (*pkg.SessionRecord, error) {
	all, err := records.List(ctx)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "list session records failed")
	}
	for i := range all {
		question := all[i].Question
		if question != nil && question.IsOpen() && question.ID == questionID &&
			all[i].RoutesToOperator() {
			return &all[i], nil
		}
	}
	return nil, nil
}

// recordQuestionPushRequest declares the store item for a record's open question,
// from the same card the board rendered.
//
// ⚠️ The provenance is `hook`, not `explicit`: the menu arm refuses to type an
// answer for any other class, so an `explicit` item would accept the click and
// never deliver it.
//
// ⚠️ OperatorOnly keeps the card on the board the operator acted on; without it
// the ownership rule could route the new item to a manager's feed.
func recordQuestionPushRequest(record pkg.SessionRecord) pkg.PushRequest {
	card := recordBoardItem(pkg.SessionRecordRead{SessionRecord: record}, nil)
	request := pkg.PushRequest{
		ProducerID:      card.ProducerID,
		ProducerKind:    card.ProducerKind,
		ProvenanceClass: pkg.HookProvenanceClass,
		LivenessRef:     card.LivenessRef,
		DedupKey:        pkg.DedupKey(card.QuestionID),
		InterruptClass:  card.InterruptClass,
		Payload:         card.Payload,
		AnswerMechanism: card.AnswerMechanism,
		QuestionID:      card.QuestionID,
		AskedAt:         card.AskedAt,
		OperatorOnly:    true,
	}
	if card.AnswerMechanism == pkg.MessageAnswerMechanism {
		request.Options = card.Options
	}
	if record.Question.Kind == pkg.ChoiceSessionRecordQuestionKind {
		request.AskTool = pkg.AskUserQuestionTool
	}
	return request
}
