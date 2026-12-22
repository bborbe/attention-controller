// DeliveryRetry.tsx — the delivery line of an answered-but-undelivered card:
// the named waiting reason and, where the endpoint accepts one, a Retry control.
//
// It is part of the card, so the answered filter alone decides whether it is on
// the board.
import { useState } from "react";
import type { BoardItem } from "./types";
import { retryDelivery } from "./api";

export interface DeliveryRetryProps {
  item: BoardItem;
  onChanged: () => void;
}

// Reasons the retry endpoint always refuses: the answer expired, an operator
// hold is active, the hold state is unreadable, or the submission is uncertain
// and must be reconciled before any resend.
const NON_RETRYABLE_REASONS = new Set([
  "operator_hold",
  "hold_unverifiable",
  "answer_expired",
  "submission_uncertain",
]);

function awaitingDelivery(item: BoardItem): boolean {
  const pending = item.board?.pending_delivery_status ?? "";
  if (pending !== "") return pending === "waiting";
  const status = item.board?.delivery_status ?? "";
  return status === "retrying" || status === "failed";
}

// retryAllowed reports whether the Retry control is offered: only a waiting
// pending-delivery entry whose reason is retryable and whose answer is not
// `sent_unrecorded` (which the endpoint refuses).
function retryAllowed(item: BoardItem): boolean {
  if ((item.board?.pending_delivery_status ?? "") !== "waiting") return false;
  if (NON_RETRYABLE_REASONS.has(item.board?.pending_delivery_reason_code ?? "")) {
    return false;
  }
  return item.answer_delivery !== "sent_unrecorded";
}

function waitingReason(item: BoardItem): string {
  return (
    item.board?.pending_delivery_reason ||
    item.board?.delivery_reason ||
    "Waiting for delivery"
  );
}

export default function DeliveryRetry({ item, onChanged }: DeliveryRetryProps) {
  const [busy, setBusy] = useState(false);
  const [refusal, setRefusal] = useState("");
  if (!awaitingDelivery(item)) return null;
  // The card's "undeliverable" line already names the reason.
  const showReason = !item.board?.undeliverable;
  const canRetry = retryAllowed(item);
  if (!showReason && !canRetry) return null;

  async function retry() {
    setBusy(true);
    setRefusal("");
    try {
      const response = await retryDelivery(item.item_id);
      if (response.ok) {
        onChanged();
        return;
      }
      setRefusal(await refusalMessage(response));
    } catch (err) {
      setRefusal(err instanceof Error && err.message ? err.message : "Retry failed");
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="delivery-wait" data-delivery-wait>
      {showReason ? (
        <span className="delivery-reason">Not delivered yet: {waitingReason(item)}</span>
      ) : null}
      {canRetry ? (
        <button
          type="button"
          className="delivery-retry"
          data-delivery-retry
          disabled={busy}
          onClick={retry}
        >
          Retry
        </button>
      ) : null}
      {refusal ? (
        <span className="delivery-refusal" data-delivery-refusal role="alert">
          {refusal}
        </span>
      ) : null}
    </div>
  );
}

// refusalMessage reads libhttp's JSON error envelope
// (`{"error":{"code":...,"message":...,"details":{"reason":...}}}`); a body in
// any other shape falls back to the status text.
async function refusalMessage(response: Response): Promise<string> {
  try {
    const body = (await response.json()) as {
      error?: { message?: string; details?: { reason?: unknown } };
    };
    const detail = body?.error?.details?.reason;
    if (typeof detail === "string" && detail) return detail;
    const message = body?.error?.message;
    if (typeof message === "string" && message) return message;
  } catch {
    // Non-JSON refusal body: fall through to the status text.
  }
  return response.statusText || `Retry refused (${response.status})`;
}
