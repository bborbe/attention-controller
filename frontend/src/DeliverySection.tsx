// DeliverySection.tsx — the board's "ANSWERS AWAITING DELIVERY" section.
//
// Answered-but-undelivered cards appear here until delivery is resolved: per
// card, answer saved, the named waiting reason, the session id and a Retry
// control. The section renders independently of the answered-card hide filter,
// so the default view always shows it.
import { useState } from "react";
import type { BoardItem } from "./types";
import { retryDelivery } from "./api";

export interface DeliverySectionProps {
  items: BoardItem[];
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

export default function DeliverySection({ items, onChanged }: DeliverySectionProps) {
  const [busy, setBusy] = useState<Record<string, boolean>>({});
  const [refusal, setRefusal] = useState<{ itemID: string; message: string } | null>(null);
  const awaiting = items.filter(awaitingDelivery);
  if (awaiting.length === 0) return null;

  async function retry(itemID: string) {
    setBusy((prev) => ({ ...prev, [itemID]: true }));
    setRefusal(null);
    try {
      const response = await retryDelivery(itemID);
      if (response.ok) {
        onChanged();
        return;
      }
      setRefusal({ itemID, message: await refusalMessage(response) });
    } catch (err) {
      setRefusal({
        itemID,
        message: err instanceof Error && err.message ? err.message : "Retry failed",
      });
    } finally {
      setBusy((prev) => {
        const next = { ...prev };
        delete next[itemID];
        return next;
      });
    }
  }

  return (
    <section className="delivery-section" data-delivery-section>
      <h2 className="delivery-section-title">ANSWERS AWAITING DELIVERY</h2>
      <ul className="delivery-section-list">
        {awaiting.map((item) => (
          <li key={item.item_id} className="delivery-item" data-delivery-item={item.item_id}>
            <span className="delivery-saved">Answer saved</span>
            <span className="delivery-reason">{waitingReason(item)}</span>
            <span className="delivery-session">{item.producer_id}</span>
            {retryAllowed(item) ? (
              <button
                type="button"
                className="delivery-retry"
                data-delivery-retry
                disabled={busy[item.item_id] === true}
                onClick={() => retry(item.item_id)}
              >
                Retry
              </button>
            ) : null}
            {refusal && refusal.itemID === item.item_id ? (
              <span className="delivery-refusal" data-delivery-refusal role="alert">
                {refusal.message}
              </span>
            ) : null}
          </li>
        ))}
      </ul>
    </section>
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
