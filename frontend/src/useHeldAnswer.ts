import { useCallback, useEffect, useRef, useState } from "react";
import { answer, answerKeepalive, boardClient } from "./api";
import { lockAnswered } from "./cardState";
import { answerFailureMessage } from "./itemView";
import type { Item } from "./types";

export interface HeldAnswer {
  itemID: string;
  decision: "allow" | "deny";
  // invocationID is the hook invocation the card was showing when the operator
  // clicked. It rides the answer so a delayed click releases the prompt it was
  // made on: the server refuses a decision naming an invocation that no longer
  // holds the card, rather than binding it to a replacement prompt.
  invocationID: string;
}

export interface HeldAnswerApi {
  held: HeldAnswer | null;
  decide: (itemID: string, decision: "allow" | "deny", invocationID?: string) => void;
  undo: () => void;
  cancelIfAnswered: (items: Item[]) => void;
}

// The hold window: long enough to undo a misclick, short enough that the asking
// session is not kept waiting. The e2e contract measures a 4–5 s
// click-to-delivery delta, so this value is load-bearing.
const HOLD_MS = 4500;
// A decision inside this window after the previous one is swallowed, so the
// second half of a double-click cannot answer the next card.
const SUPPRESS_MS = 400;

// useHeldAnswer holds a permission card's Allow/Deny for HOLD_MS before the
// answer reaches the store. Undo (button or `U`) cancels it; answering another
// card flushes it; leaving the page delivers it with keepalive so a held answer
// is never dropped. The hold is client-side — the schema has no reopen endpoint.
export function useHeldAnswer(
  onChanged: () => void,
  onFailed: (itemID: string, status: number, body: string) => void = () => undefined,
): HeldAnswerApi {
  const [held, setHeld] = useState<HeldAnswer | null>(null);
  const timerRef = useRef<number | null>(null);
  const heldRef = useRef<HeldAnswer | null>(null);
  const lastDecisionRef = useRef<number>(0);

  const clearTimer = useCallback(() => {
    if (timerRef.current !== null) {
      clearTimeout(timerRef.current);
      timerRef.current = null;
    }
  }, []);

  const deliver = useCallback(
    (pending: HeldAnswer) => {
      clearTimer();
      heldRef.current = null;
      setHeld(null);
      void answer(pending.itemID, {
        ...boardClient(),
        decision: pending.decision,
        invocation_id: pending.invocationID,
      })
        .then(async (response) => {
          if (response.ok) {
            // Lock the card on the POST itself: the board read may be seconds away.
            lockAnswered(pending.itemID, `decision: ${pending.decision}`);
          } else {
            const body = await response.text();
            if (answerFailureMessage(response.status, body).answered) {
              lockAnswered(pending.itemID, "already answered");
            }
            onFailed(pending.itemID, response.status, body);
          }
          onChanged();
        })
        .catch((error: unknown) => {
          onFailed(pending.itemID, 0, String(error));
          onChanged();
        });
    },
    [clearTimer, onChanged, onFailed],
  );

  const decide = useCallback(
    (itemID: string, decision: "allow" | "deny", invocationID = "") => {
      const now = Date.now();
      if (now - lastDecisionRef.current < SUPPRESS_MS) {
        return;
      }
      lastDecisionRef.current = now;
      const previous = heldRef.current;
      if (previous && previous.itemID !== itemID) {
        deliver(previous);
      }
      const next: HeldAnswer = { itemID, decision, invocationID };
      heldRef.current = next;
      setHeld(next);
      clearTimer();
      timerRef.current = window.setTimeout(() => deliver(next), HOLD_MS);
    },
    [clearTimer, deliver],
  );

  const undo = useCallback(() => {
    clearTimer();
    heldRef.current = null;
    setHeld(null);
    onChanged();
  }, [clearTimer, onChanged]);

  const cancelIfAnswered = useCallback(
    (items: Item[]) => {
      const current = heldRef.current;
      if (!current) {
        return;
      }
      // Answered elsewhere (a record, or an open item carrying another arm's
      // answer) or gone from the board (closed): the hold is moot.
      const found = items.find((item) => item.item_id === current.itemID);
      if (!found || found.state !== "open" || found.answered_at) {
        clearTimer();
        heldRef.current = null;
        setHeld(null);
      }
    },
    [clearTimer],
  );

  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      // Never steal a keystroke: a held modifier is another shortcut, and a
      // focused field is the operator typing.
      if (event.metaKey || event.ctrlKey || event.altKey) {
        return;
      }
      const target = event.target as HTMLElement | null;
      if (
        target &&
        (target.tagName === "INPUT" || target.tagName === "TEXTAREA" || target.isContentEditable)
      ) {
        return;
      }
      if ((event.key === "u" || event.key === "U") && heldRef.current) {
        event.preventDefault();
        undo();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [undo]);

  useEffect(() => {
    const onHide = () => {
      const current = heldRef.current;
      if (current) {
        answerKeepalive(current.itemID, {
          ...boardClient(),
          decision: current.decision,
          invocation_id: current.invocationID,
        });
        heldRef.current = null;
        // The hold timer must not survive the page: a back/forward-cache restore
        // would fire it and POST the answer a second time.
        clearTimer();
      }
    };
    window.addEventListener("pagehide", onHide);
    return () => window.removeEventListener("pagehide", onHide);
  }, [clearTimer]);

  return { held, decide, undo, cancelIfAnswered };
}
