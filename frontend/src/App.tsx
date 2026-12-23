import { useCallback, useEffect, useRef, useState } from "react";
import type { BoardItem } from "./types";
import { fetchBoard, seen, subscribeItems, takePrefetchedBoard } from "./api";
import Card from "./Card";
import DeliveryBadge from "./DeliveryBadge";
import { useHeldAnswer } from "./useHeldAnswer";
import {
  beginBoardRead,
  isAnswerLocked,
  pruneCardStates,
  settleAnsweredLock,
  syncSignature,
  updateCardState,
  useAnswerLocks,
} from "./cardState";
import { createBoardLoader } from "./boardLoader";
import type { BoardLoader } from "./boardLoader";
import { answerFailureMessage, hiddenByHideLevel, isDimmed, signatureOf } from "./itemView";
import type { HideLevel } from "./itemView";

const HIDE_PARAM = "hide";
const HIDE_NONE = "none";
const HIDE_PENDING = "pending";
// The three levels of the answered filter, in the order the control offers
// them: each hides strictly more than the one before. The label names the set
// the level hides; the `hide` parameter names the same set, with `all` spelled
// by the parameter's absence (the default).
const HIDE_LEVELS: { value: HideLevel; label: string }[] = [
  { value: "none", label: "Hide none" },
  { value: "pending", label: "Hide undelivered" },
  { value: "all", label: "Hide all answered" },
];
const FLAGS_PARAM = "flags";
const FLAGS_FLAGGED = "flagged";
const FLAGS_NONE = "none";
// The third filter, and the only one that hides rows the OPERATOR hid. Same
// convention as the other two: the parameter names the set that is hidden, so
// `hidden=none` is the spelling that brings them back. Independent of both
// others — reading it must never touch `hide` or `flags`, which is the coupling
// attention-item-flagging.md § Two filters records as a past defect.
const HIDDEN_PARAM = "hidden";
const HIDDEN_NONE = "none";
const KIND_PARAM = "producer_kind";
const KIND_ALL = "all";
const KIND_DEFAULT = "manager";
// How long a stale-card failure line is shown before the board re-reads the
// store, so the outcome is read before the card turns into its record.
const STALE_RELOAD_MS = 1500;
// How long a board-level close note ("Acknowledged.") stays up after its card left.
const BOARD_NOTE_MS = 8000;

interface Filters {
  hide: HideLevel;
  flagsOn: boolean;
  hiddenOn: boolean;
  kind: string;
}

// readHideLevel maps the `hide` parameter onto the three levels. An absent or
// unrecognised value falls back to `all`, the default, so a stale bookmark
// never silently disables the filter.
function readHideLevel(p: URLSearchParams): HideLevel {
  const raw = p.get(HIDE_PARAM);
  if (raw === HIDE_NONE) return "none";
  if (raw === HIDE_PENDING) return "pending";
  return "all";
}

function readFilters(): Filters {
  const p = new URLSearchParams(window.location.search);
  return {
    hide: readHideLevel(p),
    flagsOn: p.get(FLAGS_PARAM) !== FLAGS_NONE,
    hiddenOn: p.get(HIDDEN_PARAM) !== HIDDEN_NONE,
    kind: p.get(KIND_PARAM) || KIND_DEFAULT,
  };
}

function writeFilter(name: string, value: string | null) {
  const url = new URL(window.location.href);
  if (value === null) url.searchParams.delete(name);
  else url.searchParams.set(name, value);
  window.history.replaceState(null, "", url);
}

// The filter switch: the track carries the state in colour, the knob in position.
const SWITCH = (
  <svg className="switch" viewBox="0 0 44 24" aria-hidden="true" focusable="false">
    <rect className="switch-track" x="1" y="1" width="42" height="22" rx="11" />
    <circle className="switch-knob" cx="12" cy="12" r="8" />
  </svg>
);

export default function App() {
  const [items, setItems] = useState<BoardItem[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  // A failed re-read after a good load: the last board stays rendered and the
  // failure is named inline.
  const [refreshError, setRefreshError] = useState<string | null>(null);
  const [filters, setFilters] = useState<Filters>(readFilters);
  const [tracking, setTracking] = useState(true);
  const [boardNote, setBoardNote] = useState<{ text: string; error: boolean } | null>(null);
  const seenRef = useRef<Set<string>>(new Set());
  const loadedRef = useRef(false);
  const noteTimerRef = useRef<number | null>(null);
  const kindRef = useRef(filters.kind);
  kindRef.current = filters.kind;

  // The id of the answer the board is holding back, so the card-state prune
  // never drops the state of a card the operator just decided.
  const heldIDRef = useRef<string | null>(null);

  // One loader per board: at most one read in flight plus one trailing re-read,
  // and a response older than the last applied one is dropped (boardLoader.ts).
  const readSeqRef = useRef(0);
  const loaderRef = useRef<BoardLoader | null>(null);
  if (loaderRef.current === null) {
    loaderRef.current = createBoardLoader<BoardItem[]>({
      // The first read consumes the fetch main.tsx started before React mounted.
      read: () => {
        readSeqRef.current = beginBoardRead();
        return takePrefetchedBoard() ?? fetchBoard();
      },
      apply: (next) => {
        const ids = new Set<string>();
        for (const item of next) {
          ids.add(item.item_id);
          syncSignature(item.item_id, signatureOf(item));
          settleAnsweredLock(item.item_id, isDimmed(item), readSeqRef.current);
          // The board records that it painted a card, once: before any
          // answered/flag filter parks it, but only for the kind view's rows —
          // a card the kind view withholds was never painted.
          const kind = kindRef.current;
          const painted = kind === KIND_ALL || item.producer_kind === kind || !!item.board?.uncovered;
          if (painted && !item.displayed_at && !seenRef.current.has(item.item_id)) {
            seenRef.current.add(item.item_id);
            seen(item.item_id);
          }
        }
        if (heldIDRef.current !== null) ids.add(heldIDRef.current);
        pruneCardStates(ids);
        loadedRef.current = true;
        setItems(next);
        setError(null);
        setRefreshError(null);
      },
      fail: (err) => {
        // A failed re-read (an unreadable frame, a transient 500) leaves the last
        // rendered board in place untouched; only a board that never loaded
        // shows the error.
        if (!loadedRef.current) setError(err.message);
        else setRefreshError(err.message);
      },
    });
  }
  const load = useCallback(() => loaderRef.current?.request(), []);

  const onHeldFailed = useCallback(
    (itemID: string, status: number, body: string) => {
      const failure =
        status === 0
          ? { text: `Answer failed - ${body}`, stale: false, reload: false }
          : answerFailureMessage(status, body);
      updateCardState(itemID, { note: { text: failure.text, error: true } });
      if (failure.reload) {
        window.setTimeout(() => window.location.reload(), STALE_RELOAD_MS);
      } else if (failure.stale) {
        window.setTimeout(load, STALE_RELOAD_MS);
      }
    },
    [load],
  );

  useAnswerLocks();
  const { held, decide, undo, cancelIfAnswered } = useHeldAnswer(load, onHeldFailed);
  heldIDRef.current = held ? held.itemID : null;

  useEffect(() => {
    load();
    return subscribeItems(load, setTracking);
  }, [load]);

  useEffect(() => {
    if (items) {
      cancelIfAnswered(items);
    }
  }, [items, cancelIfAnswered]);

  const showBoardNote = useCallback((text: string, isError: boolean) => {
    if (noteTimerRef.current !== null) clearTimeout(noteTimerRef.current);
    setBoardNote({ text, error: isError });
    noteTimerRef.current = window.setTimeout(() => setBoardNote(null), BOARD_NOTE_MS);
  }, []);

  if (error) return <p className="err">Could not read the board: {error}</p>;
  if (!items) return <p className="subtitle">Loading…</p>;

  const kindAll = filters.kind === KIND_ALL;
  // A card no live manager can relay is shown whatever its kind (the retired
  // server-rendered board's filterByProducerKind rule): the managers-only view
  // rests on a manager relaying the worker's question, and an uncovered card has
  // no manager to relay it.
  const kindMatches = (item: BoardItem) =>
    kindAll || item.producer_kind === filters.kind || !!item.board?.uncovered;

  // The rows the kind filter withholds that the operator would otherwise see:
  // a record the answered filter already parks is not counted, so only the rows
  // the answered filter at its current level lets through count.
  const kindHidden = kindAll
    ? 0
    : items.filter(
        (item) => !kindMatches(item) && !hiddenByHideLevel(item, filters.hide),
      ).length;

  // The rows the three-level control has something to act on: every card the
  // control can hide (store-held or submitted), independent of the current
  // level and the other filters.
  const hideableCount = items.filter((item) => isDimmed(item) || isAnswerLocked(item.item_id)).length;

  const visible = items.filter((item) => {
    const flagged = !!item.flagged_at;
    if (held && item.item_id === held.itemID) return false;
    if (hiddenByHideLevel(item, filters.hide)) return false;
    // Answered on this page, not yet in a board read: hidden like any answered card.
    if (filters.hide !== "none" && isAnswerLocked(item.item_id)) return false;
    if (filters.flagsOn && flagged) return false;
    if (filters.hiddenOn && item.hidden_at) return false;
    if (!kindMatches(item)) return false;
    return true;
  });

  // The rows the operator hid, counted the same way kindHidden is: a row parked
  // by another filter is already off the board, so counting it here would offer
  // a restore for something the operator cannot see anyway. The kind filter
  // counts too — a hidden `session` card under `producer_kind=manager` stays off
  // the board with this switch off, so counting it would make the chip promise a
  // card that turning the switch cannot bring back.
  const hiddenHidden = filters.hiddenOn
    ? items.filter(
        (item) =>
          !!item.hidden_at &&
          !hiddenByHideLevel(item, filters.hide) &&
          (!filters.flagsOn || !item.flagged_at) &&
          kindMatches(item),
      ).length
    : 0;

  // The undo bar names what is held: the held card's ask, single-lined.
  const heldItem = held ? items?.find((item) => item.item_id === held.itemID) : undefined;
  const heldTitle = held ? (heldItem?.payload || held.itemID).replace(/\s+/g, " ").trim() : "";

  // The level is written by its own parameter only; `all` is the default and is
  // spelled by the parameter's absence, matching the other filters' convention
  // that the parameter names the set that is hidden.
  function setHideLevel(level: HideLevel) {
    writeFilter(HIDE_PARAM, level === "all" ? null : level);
    setFilters({ ...filters, hide: level });
  }

  function toggleFlags() {
    const next = !filters.flagsOn;
    writeFilter(FLAGS_PARAM, next ? FLAGS_FLAGGED : FLAGS_NONE);
    setFilters({ ...filters, flagsOn: next });
  }

  // Restoring is per filter, never a global unpark: this switch writes only its
  // own parameter and leaves `hide` and `flags` exactly where they were.
  function toggleHidden() {
    const next = !filters.hiddenOn;
    writeFilter(HIDDEN_PARAM, next ? null : HIDDEN_NONE);
    setFilters({ ...filters, hiddenOn: next });
  }

  const kindHref = (() => {
    const url = new URL(window.location.href);
    url.searchParams.set(KIND_PARAM, kindAll ? KIND_DEFAULT : KIND_ALL);
    return url.pathname + url.search;
  })();

  return (
    <div>
      <div className="board-header">
        <h1>Attention</h1>
        <DeliveryBadge items={items} onChanged={load} />
      </div>
      <div className="board-controls">
        <a className="board-filter" href={kindHref} data-board-kind data-all-kinds={kindAll}>
          {SWITCH}
          <span className="switch-label">{kindAll ? "Managers only" : "Show all kinds"}</span>
        </a>
        {kindHidden > 0 ? (
          <span className="kind-hidden" data-kind-hidden>
            {kindHidden} hidden
          </span>
        ) : null}
        {/* Rendered only when it has something to act on: at least one card
            the control can hide (store-held or submitted). On a board with
            neither, the control would be inert. */}
        {hideableCount > 0 ? (
          <div className="hide-levels" role="radiogroup" aria-label="Answered cards" data-hide-levels>
            {HIDE_LEVELS.map((level) => (
              <button
                key={level.value}
                type="button"
                role="radio"
                className="hide-level"
                data-hide-level={level.value}
                aria-checked={filters.hide === level.value}
                onClick={() => setHideLevel(level.value)}
              >
                {level.label}
              </button>
            ))}
          </div>
        ) : null}
        <button
          type="button"
          className="board-filter flag-filter"
          role="switch"
          data-flag-filter
          aria-checked={filters.flagsOn}
          onClick={toggleFlags}
        >
          {SWITCH}
          <span className="switch-label">Hide flagged</span>
        </button>
        {/* Rendered only when it has something to act on: on a board with
            nothing hidden the switch was an inert control the operator read as
            broken (2026-12-12, 21 rows and 0 hidden). It stays while
            `hidden=none` is on the URL, so a revealed board can be re-hidden. */}
        {hiddenHidden > 0 || !filters.hiddenOn ? (
          <>
            <button
              type="button"
              className="board-filter hidden-filter"
              role="switch"
              data-hidden-filter
              aria-checked={filters.hiddenOn}
              onClick={toggleHidden}
            >
              {SWITCH}
              <span className="switch-label">Hide cards you hid</span>
            </button>
            {hiddenHidden > 0 ? (
              <span className="hidden-count" data-hidden-count>
                {hiddenHidden} hidden
              </span>
            ) : null}
          </>
        ) : null}
        <span className="stream-stale" data-stream-stale hidden={tracking}>
          Not tracking the store - showing the last known state.
        </span>
        {/* In the control row, not above the list, so showing it never moves
            the first card. */}
        {refreshError ? (
          <span className="err refresh-error" data-refresh-error>
            Could not refresh the board: {refreshError}
          </span>
        ) : null}
        {boardNote ? (
          <span className={`note board-note${boardNote.error ? " failed" : ""}`}>{boardNote.text}</span>
        ) : null}
      </div>
      <div data-undo-bar className={`undo-bar${held ? " is-active" : ""}`}>
        <span className="undo-verb">{held ? (held.decision === "allow" ? "Approved" : "Denied") : ""}</span>
        <span className="undo-title">{heldTitle}</span>
        <button type="button" className="undo-button" data-undo onClick={undo}>
          Undo · U
        </button>
      </div>
      {visible.length === 0 ? (
        <p className="empty">
          {kindAll
            ? "Nothing needs attention."
            : "No cards of this kind need attention. The others are hidden by the kind filter above."}
        </p>
      ) : (
        <ul className="items">
          {visible.map((item) => (
            <Card
              key={item.item_id}
              item={item}
              onChanged={load}
              onDecide={decide}
              onClosed={showBoardNote}
            />
          ))}
        </ul>
      )}
    </div>
  );
}
