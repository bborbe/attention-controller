// DeliveryBadge.tsx — the board header's delivery-outbox badge. It counts the
// cards whose answer is retrying or failed and, opened, lists each with its
// status, reason, age and a link to the card. See deliveryOutbox.ts for the
// derivation and the level thresholds.
import { useEffect, useState } from "react";
import type { BoardItem } from "./types";
import { deliveryEntries, deliveryLevel } from "./deliveryOutbox";
import type { DeliveryLevel } from "./deliveryOutbox";

const LEVEL_LABEL: Record<DeliveryLevel, string> = {
  none: "",
  ok: "answers delivering",
  slow: "delivery slow",
  failed: "delivery failed",
};

// How often the badge re-derives its age, so a retrying answer crosses SLOW_MS
// while the operator watches.
const TICK_MS = 5000;

function formatAge(ageMs: number | null): string {
  if (ageMs === null) return "age unknown";
  const s = Math.floor(ageMs / 1000);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h}h`;
  return `${Math.floor(h / 24)}d`;
}

// cardHref links to a card, forcing the "hide answered" filter OFF first: the
// cards this badge counts are mostly answered, and App.tsx reads an ABSENT
// `hide` param as hide-on — so deleting it would leave the linked card hidden
// and the #card anchor with no target. `hide=none` is the show-answered value.
function cardHref(itemID: string): string {
  const url = new URL(window.location.href);
  url.searchParams.set("hide", "none");
  url.hash = `#card-${itemID}`;
  return url.pathname + url.search + url.hash;
}

export default function DeliveryBadge({ items }: { items: BoardItem[] }) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const t = window.setInterval(() => setNow(Date.now()), TICK_MS);
    return () => window.clearInterval(t);
  }, []);

  const entries = deliveryEntries(items, now);
  const level = deliveryLevel(entries);
  if (level === "none") return null;

  return (
    <details className={`delivery-badge level-${level}`} data-delivery-badge data-level={level}>
      <summary
        className="delivery-badge-summary"
        aria-label={`${entries.length} answers not delivered`}
      >
        <span className="delivery-badge-count">{entries.length}</span>
        <span className="delivery-badge-label">{LEVEL_LABEL[level]}</span>
      </summary>
      <ul className="delivery-list">
        {entries.map((entry) => (
          <li
            key={entry.itemID}
            className="delivery-entry"
            data-delivery-entry
            data-status={entry.status}
          >
            <a className="delivery-entry-title" href={cardHref(entry.itemID)}>
              {entry.title}
            </a>
            <span className="delivery-entry-status">{entry.status}</span>
            <span className="delivery-entry-reason">
              {entry.reason || "no reason recorded"}
            </span>
            <span className="delivery-entry-age">{formatAge(entry.ageMs)}</span>
          </li>
        ))}
      </ul>
    </details>
  );
}
