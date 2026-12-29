// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/golang/glog"
)

// notifyEndedRecordQuestions wakes the board stream when a session record's
// open question is provably over by the transcript, so the board re-reads and
// drops the record card.
//
// ⚠️ It exists for the record-only card: the board renders a card from the
// session record whenever the record still holds the question open, and a
// cancelled, refused or timed-out menu emits no hook event to close the record's
// question. The store item (when one exists) closes through the transcript arm
// and its write wakes the board; a record with no store item has no write, so
// without this wake the card would wait for the record writer's next re-post.
//
// It notifies ONCE per (session, question): the record keeps its question open
// until the next question supersedes it, so a wake on every cycle would re-render
// the whole board every interval for a card the board already omits.
func (j *questionReconcileJob) notifyEndedRecordQuestions(ctx context.Context) {
	if j.records == nil || j.projector == nil || j.questionEnded == nil || j.notifier == nil {
		return
	}
	all, err := j.records.List(ctx)
	if err != nil {
		glog.Errorf("job=%s action=list_records_error error=%v", questionReconcileJobName, err)
		return
	}
	active := make(map[string]struct{}, len(j.notifiedEnded))
	for _, record := range all {
		if ctx.Err() != nil {
			return
		}
		read := j.projector.Project(record)
		question := read.Question
		if question == nil || !question.IsOpen() || !read.Live {
			continue
		}
		if !RecordQuestionEndedByTranscript(ctx, j.questionEnded, read) {
			continue
		}
		key := record.SessionID + "\x00" + question.ID
		active[key] = struct{}{}
		if _, seen := j.notifiedEnded[key]; seen {
			continue
		}
		if j.notifiedEnded == nil {
			j.notifiedEnded = map[string]struct{}{}
		}
		j.notifiedEnded[key] = struct{}{}
		j.notifier.Notify()
		glog.V(2).Infof(
			"job=%s action=notify_ended_record_question session=%s question=%s",
			questionReconcileJobName,
			record.SessionID,
			question.ID,
		)
	}
	// Drop the keys of questions no longer open on the records, so the set stays
	// bounded by the ended questions the records still hold.
	for key := range j.notifiedEnded {
		if _, still := active[key]; !still {
			delete(j.notifiedEnded, key)
		}
	}
}
