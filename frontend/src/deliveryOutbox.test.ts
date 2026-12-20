import { deliveryEntries, deliveryLevel, SLOW_MS } from "./deliveryOutbox";
import type { BoardItem } from "./types";

const NOW = Date.parse("2026-12-06T12:00:00Z");

function item(over: Record<string, unknown>): BoardItem {
  return {
    item_id: "id-1",
    payload: "a card",
    state: "answered",
    answered_at: "2026-12-06T11:59:00Z",
    board: { delivery_status: "failed", delivery_reason: "", failed_reason: "" },
    ...over,
  } as unknown as BoardItem;
}

describe("deliveryBadge", () => {
  it("counts nothing when every answer delivered", () => {
    const entries = deliveryEntries([item({ board: { delivery_status: "delivered" } })], NOW);
    expect(entries).toHaveLength(0);
    expect(deliveryLevel(entries)).toBe("none");
  });

  it("counts a failed answer and turns the level failed (red)", () => {
    const entries = deliveryEntries([item({ board: { delivery_status: "failed" } })], NOW);
    expect(entries).toHaveLength(1);
    expect(entries[0].status).toBe("failed");
    expect(deliveryLevel(entries)).toBe("failed");
  });

  it("turns the level ok while a retrying answer is younger than SLOW_MS", () => {
    const items = [
      item({
        board: { delivery_status: "retrying" },
        answered_at: new Date(NOW - 1000).toISOString(),
      }),
    ];
    const entries = deliveryEntries(items, NOW);
    expect(entries[0].status).toBe("retrying");
    expect(deliveryLevel(entries)).toBe("ok");
  });

  it("turns the level slow (amber) once a retrying answer passes SLOW_MS", () => {
    const items = [
      item({
        board: { delivery_status: "retrying" },
        answered_at: new Date(NOW - SLOW_MS - 1000).toISOString(),
      }),
    ];
    expect(deliveryLevel(deliveryEntries(items, NOW))).toBe("slow");
  });

  it("keeps a reopened-after-failure card listed (SC4)", () => {
    // The card reopened: state open, no live answered_at, the derived status
    // reads never_attempted, but answer_delivery records the failed return.
    const reopened = item({
      state: "open",
      answered_at: undefined,
      answer_delivery: "failed_returned",
      failed_answer: {
        reason: "target pane gone",
        answered_at: new Date(NOW - 5000).toISOString(),
      },
      board: { delivery_status: "never_attempted", delivery_reason: "", failed_reason: "" },
    });
    const entries = deliveryEntries([reopened], NOW);
    expect(entries).toHaveLength(1);
    expect(entries[0].status).toBe("failed");
    expect(entries[0].reason).toBe("target pane gone");
    expect(entries[0].ageMs).toBe(5000);
    expect(deliveryLevel(entries)).toBe("failed");
  });

  it("treats a failed_closed card as failed even when the derived board status is not failed", () => {
    // A card closed because its question provably ended carries the stored
    // answer_delivery fact; the badge must key on it rather than only on the
    // derived board status.
    const closed = item({
      state: "closed",
      answer_delivery: "failed_closed",
      board: { delivery_status: "never_attempted", delivery_reason: "", failed_reason: "" },
    });
    const entries = deliveryEntries([closed], NOW);
    expect(entries).toHaveLength(1);
    expect(entries[0].status).toBe("failed");
    expect(deliveryLevel(entries)).toBe("failed");
  });

  it("drops a reopened card once it is successfully answered again", () => {
    const reanswered = item({
      state: "answered",
      answer_delivery: undefined,
      failed_answer: undefined,
      board: { delivery_status: "delivered" },
    });
    expect(deliveryEntries([reanswered], NOW)).toHaveLength(0);
  });

  it("prefers the board reason, then failed_reason, then the failed answer's reason", () => {
    const items = [
      item({ item_id: "a", board: { delivery_status: "failed", delivery_reason: "arm said no" } }),
      item({
        item_id: "b",
        board: { delivery_status: "failed", delivery_reason: "", failed_reason: "reopen reason" },
      }),
      item({ item_id: "c", board: { delivery_status: "failed" }, failed_answer: { reason: "stored reason" } }),
    ];
    const entries = deliveryEntries(items, NOW);
    expect(entries.map((e) => e.reason)).toEqual(["arm said no", "reopen reason", "stored reason"]);
  });

  it("reports an unknown age when no timestamp survives", () => {
    const entries = deliveryEntries(
      [item({ answered_at: undefined, board: { delivery_status: "failed" } })],
      NOW,
    );
    expect(entries[0].ageMs).toBeNull();
  });
});
