import { deliveryEntries, deliveryLevel, oldLostEntries, OLDER_THAN_MS, SLOW_MS } from "./deliveryOutbox";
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

  it("carries the recorded answer from the live answer fields of a retrying card", () => {
    const entries = deliveryEntries(
      [
        item({
          state: "open",
          answer: { kind: "option", value: "run it" },
          board: { delivery_status: "retrying" },
        }),
      ],
      NOW,
    );
    expect(entries[0].status).toBe("retrying");
    expect(entries[0].answer).toBe("run it");
  });

  it("carries the recorded answer from failed_answer.value of a reopened (lost) card", () => {
    // The real reopened shape: live answer fields cleared, answer preserved in
    // failed_answer.value. A fixture seeding only `answer` would hide the bug
    // this asserts against.
    const reopened = item({
      state: "open",
      answered_at: undefined,
      answer_delivery: "failed_returned",
      failed_answer: { value: "stop it", reason: "session exited", answered_at: "2026-12-06T11:58:00Z" },
      board: { delivery_status: "never_attempted", delivery_reason: "", failed_reason: "" },
    });
    const entries = deliveryEntries([reopened], NOW);
    expect(entries[0].status).toBe("failed");
    expect(entries[0].answer).toBe("stop it");
  });

  it("carries a permission card's recorded decision", () => {
    const entries = deliveryEntries(
      [
        item({
          answer_mechanism: "permission",
          decision: "allow",
          board: { delivery_status: "failed" },
        }),
      ],
      NOW,
    );
    expect(entries[0].answer).toBe("decision: allow");
  });

  it("bulk-clears only lost entries older than 24 h — never retrying ones and never an unknown age", () => {
    const old = new Date(NOW - OLDER_THAN_MS - 1000).toISOString();
    const edge = new Date(NOW - OLDER_THAN_MS).toISOString();
    const young = new Date(NOW - 1000).toISOString();
    const entries = deliveryEntries(
      [
        item({ item_id: "old-lost", answered_at: old, board: { delivery_status: "failed" } }),
        item({ item_id: "edge-lost", answered_at: edge, board: { delivery_status: "failed" } }),
        item({ item_id: "young-lost", answered_at: young, board: { delivery_status: "failed" } }),
        item({ item_id: "old-retrying", answered_at: old, board: { delivery_status: "retrying" } }),
        item({ item_id: "unknown-age", answered_at: undefined, board: { delivery_status: "failed" } }),
      ],
      NOW,
    );
    expect(oldLostEntries(entries).map((e) => e.itemID)).toEqual(["old-lost"]);
  });

  it("counts a failed attempt that is still queued for another as retrying, never as lost", () => {
    const old = new Date(NOW - OLDER_THAN_MS - 1000).toISOString();
    const entries = deliveryEntries(
      [
        item({
          answered_at: old,
          board: { delivery_status: "failed", pending_delivery_status: "waiting" },
        }),
      ],
      NOW,
    );
    expect(entries[0].status).toBe("retrying");
    expect(oldLostEntries(entries)).toEqual([]);
  });
});
