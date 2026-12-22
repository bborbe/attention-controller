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

function awaitingDelivery(item: BoardItem): boolean {
  const pending = item.board?.pending_delivery_status ?? "";
  if (pending !== "") return pending === "waiting";
  const status = item.board?.delivery_status ?? "";
  return status === "retrying" || status === "failed";
}

function waitingReason(item: BoardItem): string {
  return (
    item.board?.pending_delivery_reason ||
    item.board?.delivery_reason ||
    "Waiting for delivery"
  );
}

export default function DeliverySection({ items, onChanged }: DeliverySectionProps) {
  const [busy, setBusy] = useState<string>("");
  const [refusal, setRefusal] = useState<{ itemID: string; message: string } | null>(null);
  const awaiting = items.filter(awaitingDelivery);
  if (awaiting.length === 0) return null;

  async function retry(itemID: string) {
    setBusy(itemID);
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
      setBusy("");
    }
  }

  return (
    <section className="delivery-section" data-delivery-section>
      <h2 className="delivery-section-title">ANSWERS AWAITING DELIVERY</h2>
      <ul className="delivery-list">
        {awaiting.map((item) => (
          <li key={item.item_id} className="delivery-item" data-delivery-item={item.item_id}>
            <span className="delivery-saved">Answer saved</span>
            <span className="delivery-reason">{waitingReason(item)}</span>
            <span className="delivery-session">{item.producer_id}</span>
            <button
              type="button"
              className="delivery-retry"
              data-delivery-retry
              disabled={busy === item.item_id}
              onClick={() => retry(item.item_id)}
            >
              Retry
            </button>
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

async function refusalMessage(response: Response): Promise<string> {
  try {
    const body = (await response.json()) as { reason?: string; error?: string };
    const reason = body?.reason || body?.error;
    if (reason) return reason;
  } catch {
    // Non-JSON refusal body: fall through to the status text.
  }
  return response.statusText || `Retry refused (${response.status})`;
}
