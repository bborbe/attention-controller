// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	"github.com/bborbe/collection"
	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/validation"
)

// SessionRecordRole is who the session is: a worker or a manager.
//
// ⚠️ It is deliberately narrower than the ledger's `agent`/`human`/`manager`
// vocabulary. The contract translates `agent` and `human` to `worker` (a
// hand-opened tab is a worker whose owner is `operator`), so storing the wider
// words here would leave every reader translating again.
type SessionRecordRole string

const (
	// WorkerSessionRecordRole is a session no manager spawned, or one a manager
	// spawned to do work.
	WorkerSessionRecordRole SessionRecordRole = "worker"
	// ManagerSessionRecordRole is a session that drives other sessions.
	ManagerSessionRecordRole SessionRecordRole = "manager"
)

// SessionRecordRoles is a collection of SessionRecordRole.
type SessionRecordRoles []SessionRecordRole

// AvailableSessionRecordRoles holds every legal role.
var AvailableSessionRecordRoles = SessionRecordRoles{
	WorkerSessionRecordRole,
	ManagerSessionRecordRole,
}

// String returns the role as a string.
func (r SessionRecordRole) String() string { return string(r) }

// Validate returns an error when the role is not one of
// AvailableSessionRecordRoles.
func (r SessionRecordRole) Validate(ctx context.Context) error {
	if !AvailableSessionRecordRoles.Contains(r) {
		return errors.Wrapf(ctx, validation.Error, "unknown role '%s'", r)
	}
	return nil
}

// Contains reports whether the collection holds the given role.
func (r SessionRecordRoles) Contains(role SessionRecordRole) bool {
	return collection.Contains(r, role)
}

// SessionRecordSessionType is how the session runs.
type SessionRecordSessionType string

const (
	// HeadlessSessionRecordSessionType is a wrapper-owned session with no pane.
	HeadlessSessionRecordSessionType SessionRecordSessionType = "headless"
	// TabSessionRecordSessionType is a WezTerm tab.
	TabSessionRecordSessionType SessionRecordSessionType = "tab"
)

// SessionRecordSessionTypes is a collection of SessionRecordSessionType.
type SessionRecordSessionTypes []SessionRecordSessionType

// AvailableSessionRecordSessionTypes holds every legal session type.
var AvailableSessionRecordSessionTypes = SessionRecordSessionTypes{
	HeadlessSessionRecordSessionType,
	TabSessionRecordSessionType,
}

// String returns the session type as a string.
func (t SessionRecordSessionType) String() string { return string(t) }

// Validate returns an error when the session type is not one of
// AvailableSessionRecordSessionTypes.
func (t SessionRecordSessionType) Validate(ctx context.Context) error {
	if !AvailableSessionRecordSessionTypes.Contains(t) {
		return errors.Wrapf(ctx, validation.Error, "unknown session type '%s'", t)
	}
	return nil
}

// Contains reports whether the collection holds the given session type.
func (t SessionRecordSessionTypes) Contains(sessionType SessionRecordSessionType) bool {
	return collection.Contains(t, sessionType)
}

// SessionRecordActivity is what the session is doing.
//
// ⚠️ `unknown` is NOT a member of AvailableSessionRecordActivities, and that is
// the whole point: `unknown` is a READ verdict the store derives from a stale
// `observed_at`, never a value a writer may store. A stored `unknown` would
// outlive the window that produced it and be indistinguishable from a session
// that genuinely is unknown. See UnknownSessionRecordActivity.
type SessionRecordActivity string

const (
	// StartingSessionRecordActivity is a session that has not begun its first
	// turn.
	StartingSessionRecordActivity SessionRecordActivity = "starting"
	// BusySessionRecordActivity is a turn in progress, including a session
	// blocked on an open question.
	BusySessionRecordActivity SessionRecordActivity = "busy"
	// IdleSessionRecordActivity is a turn that ended and is waiting for the next
	// prompt.
	IdleSessionRecordActivity SessionRecordActivity = "idle"
	// ExitedSessionRecordActivity is a session whose process is gone.
	ExitedSessionRecordActivity SessionRecordActivity = "exited"

	// UnknownSessionRecordActivity is the READ-ONLY verdict for a record whose
	// `observed_at` is past the freshness window.
	//
	// ⚠️ It is declared here and deliberately omitted from
	// AvailableSessionRecordActivities, so a writer that tries to post it is
	// refused while a reader can still project it.
	UnknownSessionRecordActivity SessionRecordActivity = "unknown"
)

// SessionRecordActivities is a collection of SessionRecordActivity.
type SessionRecordActivities []SessionRecordActivity

// AvailableSessionRecordActivities holds every WRITABLE activity. `unknown` is
// absent by design — see UnknownSessionRecordActivity.
var AvailableSessionRecordActivities = SessionRecordActivities{
	StartingSessionRecordActivity,
	BusySessionRecordActivity,
	IdleSessionRecordActivity,
	ExitedSessionRecordActivity,
}

// String returns the activity as a string.
func (a SessionRecordActivity) String() string { return string(a) }

// Validate returns an error when the activity is not one of
// AvailableSessionRecordActivities.
func (a SessionRecordActivity) Validate(ctx context.Context) error {
	if !AvailableSessionRecordActivities.Contains(a) {
		return errors.Wrapf(ctx, validation.Error, "unknown activity '%s'", a)
	}
	return nil
}

// Contains reports whether the collection holds the given activity.
func (a SessionRecordActivities) Contains(activity SessionRecordActivity) bool {
	return collection.Contains(a, activity)
}

// SessionRecordLocationHost is where the session's process runs.
type SessionRecordLocationHost string

const (
	// LocalSessionRecordLocationHost is a session on this Mac.
	LocalSessionRecordLocationHost SessionRecordLocationHost = "local"
	// PodSessionRecordLocationHost is a session in a k8s pod.
	PodSessionRecordLocationHost SessionRecordLocationHost = "pod"
)

// SessionRecordLocationHosts is a collection of SessionRecordLocationHost.
type SessionRecordLocationHosts []SessionRecordLocationHost

// AvailableSessionRecordLocationHosts holds every legal host.
var AvailableSessionRecordLocationHosts = SessionRecordLocationHosts{
	LocalSessionRecordLocationHost,
	PodSessionRecordLocationHost,
}

// String returns the host as a string.
func (h SessionRecordLocationHost) String() string { return string(h) }

// Validate returns an error when the host is not one of
// AvailableSessionRecordLocationHosts.
func (h SessionRecordLocationHost) Validate(ctx context.Context) error {
	if !AvailableSessionRecordLocationHosts.Contains(h) {
		return errors.Wrapf(ctx, validation.Error, "unknown location host '%s'", h)
	}
	return nil
}

// Contains reports whether the collection holds the given host.
func (h SessionRecordLocationHosts) Contains(host SessionRecordLocationHost) bool {
	return collection.Contains(h, host)
}

// SessionRecordLocation is where the session runs: a host and, for a tab, a
// pane id.
type SessionRecordLocation struct {
	// Host is `local` or `pod`.
	Host SessionRecordLocationHost `json:"host"`
	// Pane is a WezTerm pane id for a tab, empty for a headless session.
	Pane string `json:"pane,omitempty"`
}

// Validate returns an error when the location is not well formed.
func (l SessionRecordLocation) Validate(ctx context.Context) error {
	return validation.Name("Host", l.Host).Validate(ctx)
}

// SessionRecordQuestionKind is what kind of prompt is open.
type SessionRecordQuestionKind string

const (
	// PermissionSessionRecordQuestionKind is a tool-permission prompt.
	PermissionSessionRecordQuestionKind SessionRecordQuestionKind = "permission"
	// ChoiceSessionRecordQuestionKind is an AskUserQuestion call.
	ChoiceSessionRecordQuestionKind SessionRecordQuestionKind = "choice"
	// CloserSessionRecordQuestionKind is a free-text prompt at turn end.
	CloserSessionRecordQuestionKind SessionRecordQuestionKind = "closer"
	// NoSessionRecordQuestionKind is no open question.
	NoSessionRecordQuestionKind SessionRecordQuestionKind = "none"
)

// SessionRecordQuestionKinds is a collection of SessionRecordQuestionKind.
type SessionRecordQuestionKinds []SessionRecordQuestionKind

// AvailableSessionRecordQuestionKinds holds every legal question kind.
var AvailableSessionRecordQuestionKinds = SessionRecordQuestionKinds{
	PermissionSessionRecordQuestionKind,
	ChoiceSessionRecordQuestionKind,
	CloserSessionRecordQuestionKind,
	NoSessionRecordQuestionKind,
}

// String returns the kind as a string.
func (k SessionRecordQuestionKind) String() string { return string(k) }

// Validate returns an error when the kind is not one of
// AvailableSessionRecordQuestionKinds.
func (k SessionRecordQuestionKind) Validate(ctx context.Context) error {
	if !AvailableSessionRecordQuestionKinds.Contains(k) {
		return errors.Wrapf(ctx, validation.Error, "unknown question kind '%s'", k)
	}
	return nil
}

// Contains reports whether the collection holds the given kind.
func (k SessionRecordQuestionKinds) Contains(kind SessionRecordQuestionKind) bool {
	return collection.Contains(k, kind)
}

// SessionRecordQuestionChannel is the channel that can release the question
// right now.
type SessionRecordQuestionChannel string

const (
	// PermissionToolSessionRecordQuestionChannel is a tool-permission prompt
	// answered through the permission tool.
	PermissionToolSessionRecordQuestionChannel SessionRecordQuestionChannel = "permission-tool"
	// HookPermissionSessionRecordQuestionChannel is a permission prompt answered
	// by the hook.
	HookPermissionSessionRecordQuestionChannel SessionRecordQuestionChannel = "hook-permission"
	// AskHookSessionRecordQuestionChannel is an AskUserQuestion answered by the
	// hook.
	AskHookSessionRecordQuestionChannel SessionRecordQuestionChannel = "ask-hook"
	// StdinSessionRecordQuestionChannel is a prompt answered over stdin.
	StdinSessionRecordQuestionChannel SessionRecordQuestionChannel = "stdin"
	// PaneSessionRecordQuestionChannel is a prompt answered by typing into the
	// pane.
	PaneSessionRecordQuestionChannel SessionRecordQuestionChannel = "pane"
	// NoSessionRecordQuestionChannel is no channel — nothing can release it.
	NoSessionRecordQuestionChannel SessionRecordQuestionChannel = "none"
)

// SessionRecordQuestionChannels is a collection of SessionRecordQuestionChannel.
type SessionRecordQuestionChannels []SessionRecordQuestionChannel

// AvailableSessionRecordQuestionChannels holds every legal channel.
var AvailableSessionRecordQuestionChannels = SessionRecordQuestionChannels{
	PermissionToolSessionRecordQuestionChannel,
	HookPermissionSessionRecordQuestionChannel,
	AskHookSessionRecordQuestionChannel,
	StdinSessionRecordQuestionChannel,
	PaneSessionRecordQuestionChannel,
	NoSessionRecordQuestionChannel,
}

// String returns the channel as a string.
func (c SessionRecordQuestionChannel) String() string { return string(c) }

// Validate returns an error when the channel is not one of
// AvailableSessionRecordQuestionChannels.
func (c SessionRecordQuestionChannel) Validate(ctx context.Context) error {
	if !AvailableSessionRecordQuestionChannels.Contains(c) {
		return errors.Wrapf(ctx, validation.Error, "unknown question channel '%s'", c)
	}
	return nil
}

// Contains reports whether the collection holds the given channel.
func (c SessionRecordQuestionChannels) Contains(channel SessionRecordQuestionChannel) bool {
	return collection.Contains(c, channel)
}

// SessionRecordComposer is what the tab's input box holds.
type SessionRecordComposer string

const (
	// EmptySessionRecordComposer is an empty input box.
	EmptySessionRecordComposer SessionRecordComposer = "empty"
	// HasTextSessionRecordComposer is an input box with unsent text.
	HasTextSessionRecordComposer SessionRecordComposer = "has-text"
	// DialogSessionRecordComposer is an open dialog.
	DialogSessionRecordComposer SessionRecordComposer = "dialog"
	// UnknownSessionRecordComposer is an input box whose contents the writer
	// could not read.
	//
	// ⚠️ Unlike UnknownSessionRecordActivity this value IS writable: the
	// contract's field table lists `unknown` among the composer's allowed
	// values, because a pane read can genuinely fail. The read-verdict rule
	// applies to `activity`, not to `composer`.
	UnknownSessionRecordComposer SessionRecordComposer = "unknown"
)

// SessionRecordComposers is a collection of SessionRecordComposer.
type SessionRecordComposers []SessionRecordComposer

// AvailableSessionRecordComposers holds every legal composer value.
var AvailableSessionRecordComposers = SessionRecordComposers{
	EmptySessionRecordComposer,
	HasTextSessionRecordComposer,
	DialogSessionRecordComposer,
	UnknownSessionRecordComposer,
}

// String returns the composer as a string.
func (c SessionRecordComposer) String() string { return string(c) }

// Validate returns an error when the composer is not one of
// AvailableSessionRecordComposers.
func (c SessionRecordComposer) Validate(ctx context.Context) error {
	if !AvailableSessionRecordComposers.Contains(c) {
		return errors.Wrapf(ctx, validation.Error, "unknown composer '%s'", c)
	}
	return nil
}

// Contains reports whether the collection holds the given composer.
func (c SessionRecordComposers) Contains(composer SessionRecordComposer) bool {
	return collection.Contains(c, composer)
}

// SessionRecordQuestion is the open question, if any.
type SessionRecordQuestion struct {
	// ID is the question's stable id — the harness's `tool_use_id` for a
	// permission or choice prompt, and `<session_id>:closer:<turn-key>` for a
	// closer. Empty when no question is open.
	ID string `json:"id,omitempty"`
	// Kind is what kind of prompt it is.
	Kind SessionRecordQuestionKind `json:"kind"`
	// Text is the prompt's own text.
	Text string `json:"text,omitempty"`
	// Options is the choices offered.
	Options []string `json:"options,omitempty"`
	// OpenedAt is when the question opened.
	OpenedAt *libtime.DateTime `json:"opened_at,omitempty"`
	// Channel is what can release it right now.
	Channel SessionRecordQuestionChannel `json:"channel"`
}

// IsOpen reports whether a question is open.
func (q SessionRecordQuestion) IsOpen() bool {
	return q.Kind != "" && q.Kind != NoSessionRecordQuestionKind
}

// Validate returns an error when the question is not well formed.
//
// ⚠️ An empty kind is tolerated on a record that carries no question at all:
// the contract says a field with no value is ABSENT from the wire, never a zero
// value standing in for one, and a writer that omits the whole `question` object
// is the normal case for a session with nothing open.
func (q SessionRecordQuestion) Validate(ctx context.Context) error {
	if q.Kind == "" {
		return validation.Name(
			"ID",
			validation.HasValidationFunc(func(ctx context.Context) error {
				if q.ID != "" {
					return errors.Wrapf(
						ctx, validation.Error, "question id '%s' with no kind", q.ID,
					)
				}
				return nil
			}),
		).Validate(ctx)
	}
	return validation.All{
		validation.Name("Kind", q.Kind),
		validation.Name("Channel", q.Channel),
	}.Validate(ctx)
}

// SessionRecordClosed is the last question that closed.
type SessionRecordClosed struct {
	// QuestionID is the id of the last question that closed, empty when none.
	QuestionID string `json:"question_id,omitempty"`
	// By names what closed it: an action id, `pane`, `moved-on`, `replaced` or
	// `exit`.
	By string `json:"by,omitempty"`
	// Evidence is a transcript offset or a tool result; for a closer, the
	// transcript entry that started the next turn.
	Evidence string `json:"evidence,omitempty"`
}

// SessionRecord is one session's observed state, keyed by its session id.
//
// ⚠️ **`ObservedAt` is the STORE's field, not the caller's.** A writer that
// could declare its own freshness could declare itself immortal, which is the
// liveness check deleted by the party it checks. `Validate` therefore does not
// judge it — validating it here would reject every post for a zero instant.
type SessionRecord struct {
	// SessionID is the session's own CLAUDE_CODE_SESSION_ID and the record key.
	SessionID string `json:"session_id"`
	// Role is `worker` or `manager`.
	Role SessionRecordRole `json:"role,omitempty"`
	// Owner is `goal:<title>`, `topic:<title>`, `fleet` or `operator`.
	Owner string `json:"owner,omitempty"`
	// Task is the vault task title the session is anchored to.
	Task string `json:"task,omitempty"`
	// Vault is the vault the task lives in. Paired with Task.
	Vault string `json:"vault,omitempty"`
	// SessionType is `headless` or `tab`.
	SessionType SessionRecordSessionType `json:"session_type,omitempty"`
	// Location is where the session runs.
	Location *SessionRecordLocation `json:"location,omitempty"`
	// Activity is what the session is doing. `unknown` is never writable here.
	Activity SessionRecordActivity `json:"activity,omitempty"`
	// Question is the open question, if any.
	Question *SessionRecordQuestion `json:"question,omitempty"`
	// Closed is the last question that closed.
	Closed *SessionRecordClosed `json:"closed,omitempty"`
	// Composer is what a tab's input box holds. Absent for a headless session.
	Composer SessionRecordComposer `json:"composer,omitempty"`
	// TranscriptOffset is how far the writer has read the transcript, in bytes.
	TranscriptOffset int64 `json:"transcript_offset,omitempty"`
	// ObservedAt is when the store accepted this write, stamped from the store's
	// own clock.
	ObservedAt libtime.DateTime `json:"observed_at"`
}

// SessionRecords is a collection of SessionRecord.
type SessionRecords []SessionRecord

// Validate returns an error when the caller's half of the record is not well
// formed. See the type comment for why ObservedAt is not judged here.
func (r SessionRecord) Validate(ctx context.Context) error {
	return validation.All{
		validation.Name("SessionID", validation.NotEmptyString(r.SessionID)),
		validation.Name("Role", validation.HasValidationFunc(r.validateOptionalRole)),
		validation.Name("Owner", validation.HasValidationFunc(r.validateOwner)),
		validation.Name("Task", validation.HasValidationFunc(r.validateOptionalTask)),
		validation.Name("Vault", validation.HasValidationFunc(r.validateOptionalVault)),
		validation.Name(
			"SessionType",
			validation.HasValidationFunc(r.validateOptionalSessionType),
		),
		validation.Name("Location", validation.HasValidationFunc(r.validateOptionalLocation)),
		validation.Name("Activity", validation.HasValidationFunc(r.validateOptionalActivity)),
		validation.Name("Question", validation.HasValidationFunc(r.validateOptionalQuestion)),
		validation.Name("Composer", validation.HasValidationFunc(r.validateOptionalComposer)),
	}.Validate(ctx)
}

func (r SessionRecord) validateOptionalRole(ctx context.Context) error {
	if r.Role == "" {
		return nil
	}
	return r.Role.Validate(ctx)
}

// validateOwner enforces the owner vocabulary's shape.
//
// ⚠️ A bare goal or topic title is refused rather than guessed at: the prefix is
// what tells a reader whether to resolve the value against the goal or the topic
// directory, and task names collide across both.
func (r SessionRecord) validateOwner(ctx context.Context) error {
	if r.Owner == "" {
		return nil
	}
	switch r.Owner {
	case "fleet", "operator":
		return nil
	}
	if strings.HasPrefix(r.Owner, "goal:") && len(r.Owner) > len("goal:") {
		return nil
	}
	if strings.HasPrefix(r.Owner, "topic:") && len(r.Owner) > len("topic:") {
		return nil
	}
	return errors.Wrapf(
		ctx,
		validation.Error,
		"owner '%s' is not goal:<title>, topic:<title>, fleet or operator",
		r.Owner,
	)
}

// validateOptionalTask enforces that task and vault are declared together.
func (r SessionRecord) validateOptionalTask(ctx context.Context) error {
	if r.Task == "" && r.Vault != "" {
		return errors.Wrapf(ctx, validation.Error, "vault '%s' declared with no task", r.Vault)
	}
	return nil
}

// validateOptionalVault is the other half of the pairing rule.
func (r SessionRecord) validateOptionalVault(ctx context.Context) error {
	if r.Vault == "" && r.Task != "" {
		return errors.Wrapf(ctx, validation.Error, "task '%s' declared with no vault", r.Task)
	}
	return nil
}

func (r SessionRecord) validateOptionalSessionType(ctx context.Context) error {
	if r.SessionType == "" {
		return nil
	}
	return r.SessionType.Validate(ctx)
}

func (r SessionRecord) validateOptionalLocation(ctx context.Context) error {
	if r.Location == nil {
		return nil
	}
	return r.Location.Validate(ctx)
}

func (r SessionRecord) validateOptionalActivity(ctx context.Context) error {
	if r.Activity == "" {
		return nil
	}
	return r.Activity.Validate(ctx)
}

func (r SessionRecord) validateOptionalQuestion(ctx context.Context) error {
	if r.Question == nil {
		return nil
	}
	return r.Question.Validate(ctx)
}

func (r SessionRecord) validateOptionalComposer(ctx context.Context) error {
	if r.Composer == "" {
		return nil
	}
	return r.Composer.Validate(ctx)
}

// IsLive reports whether the record is inside the freshness window, measured
// against the supplied clock.
//
// ⚠️ The window is a parameter rather than a constant read here, so the boundary
// is testable on an injected clock and the one place the number lives stays
// visible at the call site — the same split SessionHeartbeat.IsFresh makes.
//
// ⚠️ A stamp in the FUTURE is not live. `now.Sub(r.ObservedAt)` is negative for a
// record dated ahead of the clock, and a negative duration is `<=` any positive
// window — so the bare comparison would report a future-dated record live
// indefinitely, which is the one reading a liveness check must never produce.
func (r SessionRecord) IsLive(now libtime.DateTime, window libtime.Duration) bool {
	age := now.Sub(r.ObservedAt)
	if age < 0 {
		return false
	}
	return age <= window
}

// SessionRecordRead is one record as a reader sees it: the stored record plus
// the freshness verdict and the activity the reader should act on.
type SessionRecordRead struct {
	SessionRecord
	// AgeSeconds is how old the record is, in whole seconds, floored at zero.
	AgeSeconds int64 `json:"age_seconds"`
	// Live is whether the record is inside the freshness window.
	Live bool `json:"live"`
}

// RoutesToOperator reports whether the record's open question is routed to the
// operator's board rather than to a manager's feed.
//
// ⚠️ A record missing `role` or `owner` routes to the operator (R16): absence
// is not evidence of a manager owner, and the fail-open default keeps the card
// visible to the operator until the writer fills both fields.
func (r SessionRecord) RoutesToOperator() bool {
	if r.Role == "" || r.Owner == "" {
		return true
	}
	return r.Owner == "operator"
}

// QuestionChannelCarriesPermissionControls reports whether a question channel
// can release a permission prompt from the board: the wrapper's own permission
// tool, or a live hook invocation holding the prompt.
func QuestionChannelCarriesPermissionControls(channel SessionRecordQuestionChannel) bool {
	return channel == PermissionToolSessionRecordQuestionChannel ||
		channel == HookPermissionSessionRecordQuestionChannel
}

// Project derives the read view of a record against the given clock and window.
//
// ⚠️ This is where `unknown` is produced, and it is the ONLY place. A stale
// record's `activity` is replaced by `unknown` here rather than stored, so the
// store never holds a value that outlives the window that produced it — the
// rule the contract states as "unknown is a read verdict, never a written
// value". `idle` is never substituted: a stale record must not read as a live
// session waiting for a prompt.
func (r SessionRecord) Project(
	now libtime.DateTime,
	window libtime.Duration,
) SessionRecordRead {
	age := now.Sub(r.ObservedAt)
	ageSeconds := int64(age / libtime.Second)
	if age < 0 {
		ageSeconds = 0
	}
	live := r.IsLive(now, window)
	projected := r
	if !live && projected.Activity != "" {
		projected.Activity = UnknownSessionRecordActivity
	}
	return SessionRecordRead{
		SessionRecord: projected,
		AgeSeconds:    ageSeconds,
		Live:          live,
	}
}

// SessionRecordProjector projects records onto their read view.
type SessionRecordProjector interface {
	// Project derives the read view of one record.
	Project(record SessionRecord) SessionRecordRead
}

// NewSessionRecordProjector creates a projector bound to one clock and window.
func NewSessionRecordProjector(
	now libtime.CurrentDateTimeGetter,
	window libtime.Duration,
) SessionRecordProjector {
	return &sessionRecordProjector{now: now, window: window}
}

type sessionRecordProjector struct {
	now    libtime.CurrentDateTimeGetter
	window libtime.Duration
}

// Project derives the read view against the projector's clock and window.
func (p *sessionRecordProjector) Project(record SessionRecord) SessionRecordRead {
	return record.Project(p.now.Now(), p.window)
}
