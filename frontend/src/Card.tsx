import type { FormEvent, KeyboardEvent, MouseEvent } from "react";
import type { BoardItem, Item, Question } from "./types";
import { answer, boardClient, close, flag, hide, jump, rate, speak, speakMessageID, cancel, unflag } from "./api";
import { lockAnswered, updateCardState, useCardState } from "./cardState";
import type { CardState, Note } from "./cardState";
import { renderCardText } from "./cardText";
import DeliveryRetry from "./DeliveryRetry";
import {
  answerFailureMessage,
  boardViewOf,
  isDimmed,
  isStoreHeld,
  recordAnswer,
  recordClient,
  signatureOf,
} from "./itemView";

interface Props {
  item: BoardItem;
  onChanged: () => void;
  onDecide: (itemID: string, decision: "allow" | "deny", invocationID?: string) => void;
  // A close note outlives its card (the row leaves the board on the stream
  // echo), so it is shown at the board level.
  onClosed: (text: string, isError: boolean) => void;
}

interface Unit {
  tab: string;
  payload: string;
  cardinality: string;
  options: { label: string; description?: string; recommended?: boolean; exclusive?: boolean }[];
}

// The jump glyph, shared by the live and the disabled control (the
// server-rendered board's terminal-prompt icon).
// The read-aloud glyph: inline SVG, as the server-rendered board drew it, so
// it does not vary with the platform's emoji font.
const SPEAK_ICON = (
  <svg className="speak-icon" viewBox="0 0 16 16" aria-hidden="true" focusable="false" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round">
    <path d="M9 2.75 5.25 5.5H2.75v5h2.5L9 13.25z" />
    <path d="M11.5 5.75a3.25 3.25 0 0 1 0 4.5" />
    <path d="M13.5 3.75a6 6 0 0 1 0 8.5" />
  </svg>
);

// The cardinality hint that rides the question line (cardinalityHint in Go):
// none for a question offering no options.
function hintOf(unit: Unit): string {
  if (unit.options.length === 0) return "";
  return unit.cardinality === "multiple" ? "pick any number" : "pick one";
}

const JUMP_ICON = (
  <svg className="jump-icon" viewBox="0 0 16 16" aria-hidden="true" focusable="false" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round">
    <path d="M3.75 3.25h8.5a1.5 1.5 0 0 1 1.5 1.5v6.5a1.5 1.5 0 0 1-1.5 1.5h-8.5a1.5 1.5 0 0 1-1.5-1.5v-6.5a1.5 1.5 0 0 1 1.5-1.5z" />
    <path d="M5.75 6.5 7.5 8.25 5.75 10" />
    <path d="M9 10h1.75" />
  </svg>
);

// A stale-card failure line is read before the board re-reads the store.
const STALE_RELOAD_MS = 1500;

// The lock text for a card the store refused with ALREADY_ANSWERED: the
// answer is recorded (by another arm or an earlier click) but this page does
// not know what it was, so the record names that instead of inventing a value.
const ALREADY_ANSWERED_TEXT = "already answered";

// answerTextOf renders the submitted answer the way recordAnswer renders the
// stored one, so the local lock shows the same line the board read will show.
function answerTextOf(entry: { kind?: string; value?: string; values?: string[] }): string {
  if (entry.kind === "skip") return "skipped";
  if (entry.kind === "hidden") return "hidden (handled elsewhere)";
  if (entry.values && entry.values.length > 0) return entry.values.join(", ");
  return entry.value ?? "";
}

function submittedAnswerText(request: Record<string, unknown>): string {
  const answers = request.answers as
    | { question: string; kind?: string; value?: string; values?: string[] }[]
    | undefined;
  if (answers && answers.length > 0) {
    return answers.map((a) => `${a.question}: ${answerTextOf(a)}`).join(" · ");
  }
  const single = request.answer as
    | { kind?: string; value?: string; values?: string[] }
    | undefined;
  return single ? answerTextOf(single) : "";
}

function unitsOf(item: Item): Unit[] {
  if (item.questions && item.questions.length > 0) {
    return item.questions.map((q: Question) => ({
      tab: q.tab,
      payload: q.payload,
      cardinality: q.cardinality || "single",
      options: q.options || [],
    }));
  }
  return [
    {
      tab: "",
      payload: item.payload,
      cardinality: item.answer_cardinality || "single",
      options: item.options || [],
    },
  ];
}

export default function Card({ item, onChanged, onDecide, onClosed }: Props) {
  const itemID = item.item_id;
  const state = useCardState(itemID, signatureOf(item));
  // The local answer lock: set the moment the answer POST succeeds (or answers
  // ALREADY_ANSWERED), so a slow board read can no longer leave an answered
  // card looking answerable. The server's own record wins once it arrives.
  const serverDimmed = isDimmed(item);
  const localLock = state.answered;
  const locked = localLock !== null && !serverDimmed;
  const dimmed = serverDimmed || locked;
  const held = isStoreHeld(item);
  const units = unitsOf(item);
  const multi = units.length > 1;
  const message = item.answer_mechanism === "message";
  const permission = item.answer_mechanism === "permission";
  const ack = item.answer_mechanism === "ack";
  // A manager park card reports a prompt parked in another session's pane. The
  // store refuses an arm-named close on it (PARK_CARD_CLOSE_WHILE_PARKED): it
  // closes when the pane's prompt resolves, so the board offers no Acknowledge.
  // ⚠️ It DOES carry a corner control, and that control HIDES rather than
  // closes — 2026-12-10. Withholding the control entirely left the operator
  // with a card they could not clear and read as broken ("3 cards without X
  // buttons"). A close would be worse than useless: it removes the card AND
  // silences the gate, because managerAnswerSuppresses reads a later park: row
  // as "this park is answered" and the wake job never re-posts. Hiding leaves
  // the item open, so the re-post stays suppressed by the open item existing
  // and the retract still closes it when the pane resolves.
  //
  // ⚠️ TWO predicates, and the split is load-bearing. `parkCard` is the identity
  // — the corner X must HIDE on both shapes, because a close silences the gate
  // either way. `parkHeld` additionally withholds the Acknowledge button, which
  // only an `ack` card would otherwise draw: a question park is a `message` card
  // carrying the pending question's options, and the answer form is what the
  // operator is meant to use.
  const parkCard =
    !dimmed && item.producer_kind === "cron" && (item.dedup_key ?? "").startsWith("park:");
  const parkHeld = ack && parkCard;
  const view = boardViewOf(item);
  const prov = view.provenance;
  // A card served from the session record carries its question channel and
  // kind. Its controls follow the channel (R12): only a permission channel
  // renders Allow/Deny, a `pane` choice or closer renders the answer form, a
  // `pane` permission renders the pane notice, and `none` renders no answer
  // control at all. A card without a channel (an attention-store item) keeps
  // the pre-record controls.
  const recordCard = !!view.question_channel;
  const channel = view.question_channel || "";
  const questionKind = view.question_kind || "";
  // A record card with no backing attention-store item cannot be answered or
  // closed through the store routes, so it offers no answer control.
  const recordBacked = view.question_backed !== false;
  const allowDeny = recordCard
    ? recordBacked &&
      view.can_release &&
      (channel === "permission-tool" || channel === "hook-permission") &&
      (questionKind === "" || questionKind === "permission")
    : permission && view.can_release;
  const answerForm = recordCard
    ? recordBacked && channel === "pane" && questionKind !== "permission"
    : message;
  // A held permission card (GateHeld, no live invocation) shows its hold
  // reason instead of an answer control on every channel, not only `pane`: a
  // headless park carries `permission-tool` or `none`, and the reason is the
  // only explanation the card can give. A record card on a non-pane channel
  // still gets no Allow/Deny while `can_release` is false.
  const paneNotice = recordCard
    ? (channel === "pane" && questionKind === "permission") || (permission && !view.can_release)
    : permission && !view.can_release;
  // A stale record card that has no answer control has nothing the operator can
  // act on and no other way off the board. Its store item is hidden, not closed:
  // the record still holds the question open, so a close would bring the card
  // back on the next read. An unbacked stale card has no store item at all and
  // the server omits it from the board.
  const recordDismissable =
    recordCard && recordBacked && view.activity === "unknown" && !allowDeny && !answerForm;
  // Flag, rate, speak and retry POST to the attention-store item; an unbacked
  // record card has no item, so every one of them would answer 404.
  const storeControls = !recordCard || recordBacked;
  // The risk the card RENDERS is the server-derived level, which may be raised
  // above the producer's declaration by the production-touching marker and the
  // payload's consequence class (pkg.RiskOf) — so a producer that under-declares
  // cannot make a destructive card read routine. The declared value is only the
  // fallback for a board read that carried none.
  const risk = view.risk || item.risk || "decision";
  const blastRadius = view.blast_radius || "";

  const set = (patch: Partial<CardState> | ((s: CardState) => Partial<CardState>)) =>
    updateCardState(itemID, patch);
  const setNote = (note: Note | null) => set({ note });

  const activeTab =
    state.activeTab !== null && units.some((u) => u.tab === state.activeTab)
      ? state.activeTab
      : units[0].tab;
  const selections = state.selections;
  const otherText = state.otherText;

  function pick(unit: Unit, label: string) {
    set((s) => {
      const current = s.selections[unit.tab] || [];
      const multiPick = unit.cardinality === "multiple";
      const opt = unit.options.find((o) => o.label === label);
      let next: string[];
      if (!multiPick) {
        next = [label];
      } else if (current.includes(label)) {
        next = current.filter((l) => l !== label);
      } else if (opt?.exclusive) {
        next = [label];
      } else {
        const keep = current.filter((l) => !unit.options.find((o) => o.label === l)?.exclusive);
        next = [...keep, label];
      }
      // Picking a named option takes the typed text with it: the text was the
      // Other control's answer, and collectAnswers would send it ahead of the pick.
      return {
        selections: { ...s.selections, [unit.tab]: next },
        otherText: { ...s.otherText, [unit.tab]: "" },
      };
    });
  }

  function typeOther(unit: Unit, value: string) {
    set((s) => ({
      otherText: { ...s.otherText, [unit.tab]: value },
      // Typing selects Other and clears every pick; emptying the field releases
      // Other rather than restoring an earlier pick.
      selections: value.trim() ? { ...s.selections, [unit.tab]: [] } : s.selections,
    }));
  }

  // The Other control's checked state is owned by the text field: a click (or a
  // keyboard move, which the browser dispatches as a click) on the option is
  // refused, and focus goes to the field instead. The field itself passes.
  function guardOther(event: MouseEvent<HTMLElement>, unit: Unit) {
    const target = event.target as HTMLElement;
    if (target.classList.contains("other")) return;
    event.preventDefault();
    const field = document.querySelector<HTMLInputElement>(
      `li.item[data-item-id="${CSS.escape(itemID)}"] .panel[data-question="${CSS.escape(unit.tab)}"] input.other`,
    );
    field?.focus();
  }

  function collectAnswers(): { question: string; kind: string; value?: string; values?: string[] }[] {
    const entries: { question: string; kind: string; value?: string; values?: string[] }[] = [];
    for (const unit of units) {
      const text = (otherText[unit.tab] || "").trim();
      if (text) {
        entries.push({ question: unit.tab, kind: "text", value: text });
        continue;
      }
      const picks = selections[unit.tab] || [];
      if (picks.length === 0) continue;
      if (unit.cardinality === "multiple") entries.push({ question: unit.tab, kind: "option", values: picks });
      else entries.push({ question: unit.tab, kind: "option", value: picks[0] });
    }
    return entries;
  }

  async function submitAnswer(kind: "send" | "skip" | "hidden") {
    const request: Record<string, unknown> = { ...boardClient() };
    if (kind === "skip" || kind === "hidden") {
      if (multi) request.answers = units.map((u) => ({ question: u.tab, kind }));
      else request.answer = { kind };
    } else {
      const entries = collectAnswers();
      if (entries.length === 0) {
        setNote({ text: "Pick an option or write an answer first.", error: true });
        return;
      }
      if (multi) request.answers = entries;
      else request.answer = entries[0].values
        ? { kind: "option", values: entries[0].values }
        : { kind: entries[0].kind, value: entries[0].value };
    }
    try {
      const res = await answer(itemID, request);
      if (res.ok) {
        setNote({ text: "Answer sent.", error: false });
        lockAnswered(itemID, submittedAnswerText(request));
        // The answered filter may take the card, and its note, off the board now.
        onClosed("Answer sent.", false);
        onChanged();
        return;
      }
      const failure = answerFailureMessage(res.status, await res.text());
      if (failure.answered) {
        // The answer IS recorded: lock the card now, then re-read the board so
        // the server's record replaces the lock text.
        setNote({ text: failure.text, error: true });
        lockAnswered(itemID, ALREADY_ANSWERED_TEXT);
        onClosed("This item was already answered.", false);
        window.setTimeout(onChanged, STALE_RELOAD_MS);
        return;
      }
      setNote({ text: failure.text, error: true });
      if (failure.reload) {
        window.setTimeout(() => window.location.reload(), STALE_RELOAD_MS);
      } else if (failure.stale) {
        window.setTimeout(onChanged, STALE_RELOAD_MS);
      }
    } catch (err) {
      setNote({ text: `Answer failed - ${String(err)}`, error: true });
    }
  }

  // closeCard is the one write behind Acknowledge and every corner X that
  // closes: open/answered -> closed, answering nothing.
  async function closeCard(acknowledged: boolean) {
    try {
      const res = await close(itemID);
      if (res.ok) {
        setNote(null);
        onClosed(acknowledged ? "Acknowledged." : "Cleared.", false);
        onChanged();
        return;
      }
      const body = await res.text();
      setNote({
        text: `${acknowledged ? "Acknowledge" : "Clear"} failed - HTTP ${res.status} - ${body}`,
        error: true,
      });
    } catch (err) {
      setNote({ text: `${acknowledged ? "Acknowledge" : "Clear"} failed - ${String(err)}`, error: true });
    }
  }

  // hideCard takes the card off the operator's board and answers nothing. It is
  // the park card's corner act, and the only act on a card the board may not
  // close: the item stays open, so the gate keeps its pointer in the store and
  // the wake job's retract still ends it.
  async function hideCard() {
    try {
      const res = await hide(itemID);
      if (res.ok) {
        setNote(null);
        onClosed("Hidden.", false);
        onChanged();
        return;
      }
      setNote({ text: `Hide failed - HTTP ${res.status} - ${await res.text()}`, error: true });
    } catch (err) {
      setNote({ text: `Hide failed - ${String(err)}`, error: true });
    }
  }

  // The corner X is the mechanism's own dominant act: on a record (answered or
  // store-held) it closes; on a permission card it is Deny (through the hold); on
  // an ack card it is Acknowledge; on a message card it is the hidden answer; on
  // a park card — either shape — it HIDES, because a close there would silence a
  // live gate.
  function cornerX() {
    if (parkCard) {
      void hideCard();
      return;
    }
    // A record card's question is open in the record, so closing the store item
    // would only bring the card back on the next read. A stale record card with
    // no answer control offers HIDE instead: the item stays open and the card
    // leaves the operator board until it is unhidden or the record changes.
    if (recordCard) {
      if (recordDismissable) {
        void hideCard();
      }
      return;
    }
    if (dimmed) {
      void closeCard(false);
      return;
    }
    if (permission) {
      // A live invocation: the X is Deny, the hold's dominant act.
      if (view.can_release) {
        onDecide(itemID, "deny", view.invocation_id);
        return;
      }
      // ⚠️ No live invocation, so the prompt can never be released — dismissing
      // it is the operator's ONLY control. Close it rather than leaving the X
      // inert (measured 2026-12-04: a dead permission card could not be cleared,
      // the click did nothing and the card stayed on the board forever).
      void closeCard(false);
      return;
    }
    if (ack) {
      void closeCard(true);
      return;
    }
    void submitAnswer("hidden");
  }

  // The optimistic rating shows only while the stored rating is still the one
  // the click was made against: once the store reports any other value (this
  // click's echo, or a later write from another arm) the stored value wins.
  const storedRating = item.rating || "";
  const shownRating =
    state.optimisticRating !== null && state.optimisticBase === storedRating
      ? state.optimisticRating
      : storedRating;

  async function toggleRating(value: "up" | "down") {
    const previous = shownRating;
    const next = previous === value ? "" : value;
    // Optimistic: the highlight flips now and reverts on failure.
    set({ optimisticRating: next, optimisticBase: storedRating });
    try {
      const res = await rate(itemID, next);
      if (!res.ok) throw new Error(`rate failed: ${res.status}`);
      set({ note: null });
      onChanged();
    } catch (err) {
      set({
        optimisticRating: null,
        optimisticBase: null,
        note: { text: `Could not rate this card: ${(err as Error).message}`, error: true },
      });
    }
  }

  async function submitFlag(event?: FormEvent) {
    event?.preventDefault();
    const reason = state.flagReason.trim();
    if (!reason) {
      setNote({ text: "Say why this card should not have reached you.", error: true });
      return;
    }
    // Cleared at submit, so the stream echo never carries a sent reason; put
    // back on failure.
    set({ flagReason: "" });
    try {
      const res = await flag(itemID, reason);
      if (!res.ok) throw new Error(`flag failed: ${res.status}`);
      setNote(null);
      onChanged();
    } catch (err) {
      set((s) => ({
        flagReason: s.flagReason || reason,
        note: { text: `Could not flag this card: ${(err as Error).message}`, error: true },
      }));
    }
  }

  async function doUnflag() {
    try {
      const res = await unflag(itemID);
      if (!res.ok) throw new Error(`unflag failed: ${res.status}`);
      setNote(null);
      onChanged();
    } catch (err) {
      setNote({ text: `Could not unflag this card: ${(err as Error).message}`, error: true });
    }
  }

  // The jump control calls the board's own endpoint, which performs the jump
  // server-side and answers 204, so the click switches WezTerm and leaves the
  // board where it was.
  async function doJump() {
    if (!view.jump_url) return;
    try {
      const res = await jump(view.jump_url);
      if (res.ok) {
        setNote({ text: "Jumped.", error: false });
        return;
      }
      setNote({ text: `Jump failed - HTTP ${res.status} - ${await res.text()}`, error: true });
    } catch (err) {
      setNote({ text: `Jump failed - ${String(err)}`, error: true });
    }
  }

  // Stop cancels by the message id /speak returned: the cancel endpoint refuses
  // an empty id, because the tts server's only default drains the shared queue.
  // So the control shows "speaking" only once it holds an id to stop, and only
  // a confirmed stop clears it — a failed one keeps it so a retry is possible.
  async function toggleSpeak() {
    if (state.speaking) {
      try {
        const res = await cancel(itemID, state.speakMessageID);
        // A 404 means the id aged out of the tts server's status table: the
        // reading is already over, so there is nothing left to stop.
        if (res.ok || res.status === 404) {
          set({ speaking: false, speakMessageID: "", note: null });
          return;
        }
        setNote({ text: `Stop reading failed - HTTP ${res.status}`, error: true });
      } catch (err) {
        setNote({ text: `Stop reading failed - ${String(err)}`, error: true });
      }
      return;
    }
    try {
      const res = await speak(itemID);
      if (!res.ok) {
        setNote({ text: `Read aloud failed - HTTP ${res.status}`, error: true });
        return;
      }
      const messageID = await speakMessageID(res);
      if (!messageID) {
        setNote({ text: "Read aloud returned no message id - it cannot be stopped here", error: true });
        return;
      }
      set({ speaking: true, speakMessageID: messageID, note: null });
    } catch (err) {
      setNote({ text: `Read aloud failed - ${String(err)}`, error: true });
    }
  }

  function onOtherKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (event.nativeEvent.isComposing || event.keyCode === 229) return;
    if (event.key === "Enter") {
      event.preventDefault();
      void submitAnswer("send");
    }
  }

  const client = dimmed ? recordClient(item) : "";

  function renderPanel(unit: Unit) {
    const multiPick = unit.cardinality === "multiple";
    const name = `q-${itemID}-${unit.tab}`;
    const text = otherText[unit.tab] || "";
    const picks = selections[unit.tab] || [];
    return (
      <div
        className="panel"
        key={unit.tab}
        data-question={unit.tab}
        data-multi-pick={multiPick}
      >
        {/* The question line leads every panel; a single-question card's
            payload is its question (card-title is the specs' hook). */}
        <div className="question">
          {multi ? renderCardText(unit.payload) : <span className="card-title">{renderCardText(unit.payload)}</span>}
          {hintOf(unit) ? <span className="hint"> ({hintOf(unit)})</span> : null}
        </div>
        {unit.options.length > 0 ? (
          <div className="options">
            {unit.options.map((o) => (
              <label key={o.label} className="option">
                <input
                  type={multiPick ? "checkbox" : "radio"}
                  data-option={o.label}
                  data-exclusive={o.exclusive ? "" : undefined}
                  name={name}
                  value={o.label}
                  checked={!text.trim() && picks.includes(o.label)}
                  onChange={() => pick(unit, o.label)}
                />
                <span className="option-body">
                  <span className="option-label">
                    {o.label}
                    {o.recommended ? <> <span className="recommended">(Recommended)</span></> : null}
                  </span>
                  {o.description ? <span className="option-desc">{o.description}</span> : null}
                </span>
              </label>
            ))}
            <label className="option option-other" onClick={(e) => guardOther(e, unit)}>
              <input
                type={multiPick ? "checkbox" : "radio"}
                name={name}
                value=""
                data-other
                checked={!!text.trim()}
                onChange={() => undefined}
              />
              <span className="option-body">
                <span className="option-label">Other…</span>
                <input
                  type="text"
                  className="other"
                  name="text"
                  placeholder="Type your answer"
                  value={text}
                  onChange={(e) => typeOther(unit, e.target.value)}
                  onKeyDown={onOtherKeyDown}
                />
              </span>
            </label>
          </div>
        ) : (
          <input
            type="text"
            className="other"
            name="text"
            placeholder="Other..."
            value={text}
            onChange={(e) => typeOther(unit, e.target.value)}
            onKeyDown={onOtherKeyDown}
          />
        )}
      </div>
    );
  }

  return (
    <li
      id={`card-${itemID}`}
      className={`item risk-${risk}${dimmed ? " dimmed" : ""}`}
      data-item-id={itemID}
      data-held={held ? "true" : "false"}
      data-answered-locally={locked ? "true" : undefined}
      data-risk={risk}
      data-blast-radius={blastRadius || undefined}
      data-producer-kind={item.producer_kind}
      data-question-channel={view.question_channel || undefined}
      data-question-kind={view.question_kind || undefined}
      data-uncovered={view.uncovered ? "true" : undefined}
      // The same field the board's Hide-flagged filter reads (App.tsx).
      data-flagged={item.flagged_at ? "true" : "false"}
    >
      {/* Every non-record card carries the corner X. On a park card its act is
          HIDE, not close — see parkCard above; `data-corner-act` lets a spec
          tell the two apart without inferring it from the label. A live record
          card has no corner close: its question is still open in the session
          record, so closing the store item would only make the card reappear.
          A stale record card with no answer control carries the corner X as a
          HIDE so it can leave the board. */}
      {!recordCard || recordDismissable ? (
        <button
          type="button"
          className="corner-x"
          data-corner-x
          data-corner-act={parkCard || recordDismissable ? "hide" : undefined}
          onClick={cornerX}
          aria-label={
            recordDismissable
              ? "Hide this card from the board"
              : parkCard
                ? "Hide this card from the board (the gate stays open)"
                : permission && !dimmed
                  ? "Deny this request"
                  : "Hide (handled elsewhere)"
          }
        >
          ✕
        </button>
      ) : null}
      {/* No read-aloud control when the server has no tts server configured:
          its endpoint is unrouted, so the control could only fail; nor on an
          unbacked record card, whose store item does not exist. */}
      {!dimmed && storeControls && view.speak_enabled ? (
        <button
          type="button"
          className="speak"
          data-speak
          onClick={toggleSpeak}
          aria-pressed={state.speaking}
          data-state={state.speaking ? "speaking" : undefined}
          aria-label={state.speaking ? "Stop reading" : "Read aloud"}
          title={state.speaking ? "Stop reading" : "Read aloud"}
        >
          {SPEAK_ICON}
        </button>
      ) : null}
      {/* The jump control: live when a pane or a session tab resolved (data-jump carries the
          board-relative /jump/{itemID} path), disabled with the same glyph when
          none did, so the corner reads the same on every card. */}
      {view.jump_url ? (
        <button
          type="button"
          className="jump-corner"
          data-jump={view.jump_url}
          aria-label="Jump to session"
          title="Jump to session"
          onClick={doJump}
        >
          {JUMP_ICON}
        </button>
      ) : view.no_jump ? (
        <button type="button" className="jump-corner" disabled aria-label="Jump to session" title="Jump to session">
          {JUMP_ICON}
        </button>
      ) : null}
      <button
        type="button"
        className="info-toggle"
        data-info-toggle
        onClick={() => set((s) => ({ infoOpen: !s.infoOpen }))}
        aria-expanded={state.infoOpen}
        aria-label="Card information"
      >
        i
      </button>

      {/* The navigation line leads the card. `About:` names what the card is
          ABOUT when that is not the session that raised it — a manager's card
          about a row it does not own — and `Raised by:` names where it came
          from. Both render only when they resolve; a card carrying neither
          link nor a session name renders no line at all. */}
      {prov.subject_href ||
      prov.task_href ||
      prov.goal_href ||
      prov.topic_href ||
      prov.session_name ? (
        <div className="provenance">
          {prov.subject_href ? (
            <span className="about">
              <span className="about-label">About:</span>{" "}
              <a href={prov.subject_href}>{prov.subject_name}</a>
            </span>
          ) : null}
          {prov.subject_href && (prov.task_href || prov.goal_href || prov.topic_href) ? (
            <span className="raised-by-label">Raised by:</span>
          ) : null}
          {prov.task_href ? (
            <span className="task">
              <a href={prov.task_href}>{prov.task_name}</a>
            </span>
          ) : null}
          {prov.goal_href ? (
            <span className="goal">
              <a href={prov.goal_href}>{prov.goal_name}</a>
            </span>
          ) : null}
          {prov.topic_href ? (
            <span className="topic">
              <a href={prov.topic_href}>{prov.topic_name}</a>
            </span>
          ) : null}
          {prov.session_name ? <span className="session-name">{prov.session_name}</span> : null}
        </div>
      ) : null}

      {view.uncovered ? (
        <div className="uncovered-reason" data-uncovered-reason>
          Shown because no live manager can relay it.
        </div>
      ) : null}

      {/* A message card's ask renders inside its answer form, below the
          context, as on the server-rendered board. */}
      {dimmed || answerForm ? null : <div className="payload card-title">{renderCardText(item.payload)}</div>}

      {item.context ? <div className="context">{renderCardText(item.context)}</div> : null}

      {/* The record's projected activity: the session's real activity inside
          the freshness window, or `unknown` when the record is stale. */}
      {view.activity ? (
        <div className="activity" data-activity={view.activity}>
          {view.activity}
        </div>
      ) : null}

      {/* The consequence class's blast radius, stated on the card even when the
          producer wrote none of its own (pkg.BlastRadiusOf). Empty for a routine
          card, so the element is absent rather than blank. */}
      {blastRadius ? (
        <div className="blast-radius" data-blast-radius-text>
          {renderCardText(blastRadius)}
        </div>
      ) : null}

      {dimmed ? (
        <div className="record">
          <div className="record-question">{renderCardText(item.payload)}</div>
          <div className="record-answer">
            answered: {locked ? localLock || ALREADY_ANSWERED_TEXT : recordAnswer(item)}
          </div>
          {client ? <div className="record-client">client: {client}</div> : null}
        </div>
      ) : null}

      {!dimmed && answerForm ? (
        <form
          className="answer"
          data-multi={multi}
          onSubmit={(e) => {
            e.preventDefault();
            void submitAnswer("send");
          }}
        >
          {multi ? (
            <div className="tabs">
              {units.map((u) => (
                <button
                  type="button"
                  key={u.tab}
                  data-tab={u.tab}
                  className={`tab${u.tab === activeTab ? " active" : ""}`}
                  onClick={() => set({ activeTab: u.tab })}
                >
                  {u.tab}
                </button>
              ))}
            </div>
          ) : null}
          {multi ? <div className="card-title">{renderCardText(item.payload)}</div> : null}
          {/* Only the active tab's panel is rendered; every panel's picks and
              text live in the card state, so switching tabs loses nothing. */}
          {renderPanel(units.find((u) => u.tab === activeTab) || units[0])}
          <div className="actions">
            <button type="button" value="skip" className="dismiss" onClick={() => submitAnswer("skip")}>
              ✕ Dismiss
            </button>
            <button type="button" value="send" className="next" onClick={() => submitAnswer("send")}>
              ✓ Submit answer
            </button>
          </div>
        </form>
      ) : null}

      {!dimmed && storeControls ? (
        <form className="flag" data-flag-control onSubmit={submitFlag}>
          <input
            className="flag-reason-input"
            type="text"
            name="reason"
            value={state.flagReason}
            onChange={(e) => set({ flagReason: e.target.value })}
            placeholder="Why should this not have reached you?"
            aria-label="Reason this card was misrouted"
          />
          {/* One submit, as on the server-rendered board. Its accessible name
              also says what it does, so "Submit flag" finds it too. */}
          <button type="submit" className="flag-submit" aria-label="⚑ Flag as misrouted — Submit flag">
            ⚑ Flag as misrouted
          </button>
        </form>
      ) : null}

      {item.flag_reason && storeControls ? (
        <div className="flag-reason-shown">
          flagged: {item.flag_reason}{" "}
          <button type="button" className="unflag" data-unflag onClick={doUnflag}>
            Unflag
          </button>
        </div>
      ) : null}

      {storeControls ? (
        <div className="rate" data-rate-control data-rating={shownRating}>
          <button
            type="button"
            data-rate="up"
            className={`rate-btn${shownRating === "up" ? " rated" : ""}`}
            aria-pressed={shownRating === "up"}
            aria-label="Good card"
            onClick={() => toggleRating("up")}
          >
            👍
          </button>
          <button
            type="button"
            data-rate="down"
            className={`rate-btn${shownRating === "down" ? " rated" : ""}`}
            aria-pressed={shownRating === "down"}
            aria-label="Should not have reached me"
            onClick={() => toggleRating("down")}
          >
            👎
          </button>
        </div>
      ) : null}

      {storeControls ? <DeliveryRetry item={item} onChanged={onChanged} /> : null}

      {view.undeliverable ? (
        <div className="delivery-undeliverable">
          undeliverable
          {view.failed_reason || view.delivery_reason
            ? ` — ${view.failed_reason || view.delivery_reason}`
            : ""}
        </div>
      ) : null}

      {!dimmed && ack && !parkHeld ? (
        <div className="actions">
          <button type="button" className="ack" data-ack onClick={() => closeCard(true)}>
            Acknowledge
          </button>
        </div>
      ) : null}

      {!dimmed && allowDeny ? (
        <div className="actions">
          <button
            type="button"
            className="dismiss"
            data-decision="deny"
            onClick={() => onDecide(itemID, "deny", view.invocation_id)}
          >
            ✕ Deny
          </button>
          <button
            type="button"
            className="next"
            data-decision="allow"
            onClick={() => onDecide(itemID, "allow", view.invocation_id)}
          >
            ✓ Allow
          </button>
        </div>
      ) : null}

      {/* No live invocation: the board cannot release this prompt, so it offers
          no answer control at all and says where the answer belongs. The jump
          control below carries the link. */}
      {!dimmed && paneNotice ? (
        <div className="pane-answer" data-pane-answer>
          {view.gate_hold_reason || "This prompt can only be answered in the pane."}
        </div>
      ) : null}

      {view.jump_command || view.jump_url ? (
        <div className="jump">
          {view.jump_command ? (
            <span>
              Approve in the session that asked: <code>{view.jump_command}</code>
            </span>
          ) : null}
        </div>
      ) : view.no_jump ? (
        <div className="jump-reason">
          <span className="no-jump">{view.no_jump}</span>
        </div>
      ) : null}

      <div className="info-panel" data-info-panel hidden={!state.infoOpen}>
        <div className="item-id">item {itemID}</div>
        <div className="producer">
          {item.producer_id} ({item.producer_kind})
        </div>
        <div className="meta">
          state {item.state}
          {item.risk ? ` · risk ${item.risk}` : ""}
        </div>
        {prov.host ? <span className="host">{prov.host}</span> : null}
        {prov.cwd ? <span className="cwd">{prov.cwd}</span> : null}
        {prov.tool ? <span className="tool">{prov.tool}</span> : null}
        {prov.pane ? <span className="pane">pane {prov.pane}</span> : null}
        {prov.pane && prov.pane_unvalidated ? <span className="unvalidated">unvalidated</span> : null}
        {!prov.pane && prov.unroutable ? <span className="unroutable">unroutable</span> : null}
        <div className="timeline" data-timeline>
          {view.timeline.map((line, i) => (
            <div className="timeline-line" key={i}>
              {line}
            </div>
          ))}
        </div>
        {view.delivery_outcome ? <div className="delivery-outcome">{view.delivery_outcome}</div> : null}
      </div>

      {state.note ? <div className={`note${state.note.error ? " failed" : ""}`}>{state.note.text}</div> : null}
    </li>
  );
}
