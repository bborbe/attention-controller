// DeliveryBadge.tsx — the board header's delivery-outbox badge. It lists the
// cards whose answer is still retrying or was lost (failed), in two separate
// groups with the operator's recorded answer on each entry, and offers a Clear
// control per entry plus one "Clear all older than 24 h". Clear closes the
// card in the store exactly as the card's corner X does (`closeCard`), keeping
// its recorded answer and delivery record. Nothing is cleared automatically.
// See deliveryOutbox.ts for the derivation and the level thresholds.
import { useEffect, useState } from "react";
import { close } from "./api";
import type { BoardItem } from "./types";
import { deliveryEntries, deliveryLevel, oldLostEntries } from "./deliveryOutbox";
import type { DeliveryEntry, DeliveryLevel } from "./deliveryOutbox";

const LEVEL_LABEL: Record<Exclude<DeliveryLevel, "failed">, string> = {
  none: "",
  ok: "answers delivering",
  slow: "delivery slow",
};

// How often the badge re-derives its age, so a retrying answer crosses SLOW_MS
// while the operator watches. The tick only re-renders: it never clears.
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

const GROUPS: { status: "retrying" | "failed"; key: string; label: string }[] = [
  { status: "retrying", key: "retrying", label: "retrying" },
  { status: "failed", key: "lost", label: "lost" },
];

export default function DeliveryBadge({
  items,
  onChanged,
}: {
  items: BoardItem[];
  onChanged: () => void;
}) {
  const [now, setNow] = useState(() => Date.now());
  const [busy, setBusy] = useState(false);
  const [refusal, setRefusal] = useState("");
  useEffect(() => {
    const t = window.setInterval(() => setNow(Date.now()), TICK_MS);
    return () => window.clearInterval(t);
  }, []);

  const entries = deliveryEntries(items, now);
  const level = deliveryLevel(entries);
  if (level === "none") return null;

  const oldLost = oldLostEntries(entries);
  const lostCount = entries.filter((entry) => entry.status === "failed").length;
  const retryingCount = entries.length - lostCount;
  const label =
    level === "failed"
      ? `not delivered: ${lostCount} lost${retryingCount > 0 ? `, ${retryingCount} retrying` : ""}`
      : LEVEL_LABEL[level];

  // clearOne closes one card in the store — the same POST the card's corner X
  // sends — then re-reads the board so the closed card leaves the badge.
  async function clearOne(entry: DeliveryEntry) {
    setBusy(true);
    setRefusal("");
    try {
      const response = await close(entry.itemID);
      if (!response.ok) {
        setRefusal(`Clear failed on "${entry.title}" - HTTP ${response.status} - ${await response.text()}`);
        return;
      }
      onChanged();
    } catch (err) {
      setRefusal(`Clear failed on "${entry.title}" - ${String(err)}`);
    } finally {
      setBusy(false);
    }
  }

  // clearOld closes every lost entry older than 24 h; retrying entries and
  // younger lost ones are never touched.
  async function clearOld() {
    setBusy(true);
    setRefusal("");
    try {
      let failed = 0;
      for (const entry of oldLost) {
        // One unreachable card must not leave the rest uncleared.
        const ok = await close(entry.itemID).then((r) => r.ok, () => false);
        if (!ok) failed += 1;
      }
      if (failed > 0) setRefusal(`Clear failed on ${failed} of ${oldLost.length} cards`);
      onChanged();
    } finally {
      setBusy(false);
    }
  }

  function renderEntry(entry: DeliveryEntry) {
    return (
      <li
        key={entry.itemID}
        className="delivery-entry"
        data-delivery-entry
        data-status={entry.status}
      >
        <a className="delivery-entry-title" href={cardHref(entry.itemID)}>
          {entry.title}
        </a>
        <span className="delivery-entry-answer" data-delivery-answer>
          {entry.answer ? `you answered: ${entry.answer}` : "answer not recorded"}
        </span>
        <span className="delivery-entry-status">
          {entry.status === "failed" ? "lost" : "retrying"}
        </span>
        <span className="delivery-entry-reason">{entry.reason || "no reason recorded"}</span>
        <span className="delivery-entry-age">{formatAge(entry.ageMs)}</span>
        <button
          type="button"
          className="delivery-clear"
          data-delivery-clear
          disabled={busy}
          onClick={() => void clearOne(entry)}
        >
          Clear
        </button>
      </li>
    );
  }

  return (
    <details className={`delivery-badge level-${level}`} data-delivery-badge data-level={level}>
      <summary
        className="delivery-badge-summary"
        aria-label={`${entries.length} answers not delivered`}
      >
        <span className="delivery-badge-count">{entries.length}</span>
        <span className="delivery-badge-label">{label}</span>
      </summary>
      <div className="delivery-list">
        {oldLost.length > 0 ? (
          <div className="delivery-bulk">
            <button
              type="button"
              className="delivery-clear-old"
              data-delivery-clear-old
              disabled={busy}
              onClick={() => void clearOld()}
            >
              Clear all older than 24 h ({oldLost.length})
            </button>
          </div>
        ) : null}
        {refusal ? (
          <div className="delivery-refusal" data-delivery-refusal role="alert">
            {refusal}
          </div>
        ) : null}
        {GROUPS.map((group) => {
          const groupEntries = entries.filter((entry) => entry.status === group.status);
          if (groupEntries.length === 0) return null;
          return (
            <section
              key={group.key}
              className="delivery-group"
              data-delivery-group={group.key}
            >
              <h3 className="delivery-group-title" data-delivery-group-title>
                {group.label} ({groupEntries.length})
              </h3>
              <ul className="delivery-group-list">{groupEntries.map(renderEntry)}</ul>
            </section>
          );
        })}
      </div>
    </details>
  );
}
