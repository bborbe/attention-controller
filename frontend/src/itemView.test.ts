// answerFailureMessage decides how the board reacts to a failed answer: re-read
// the queue for a stale card, reload the document for a stale board token.
import { describe, expect, it } from "vitest";
import { answerFailureMessage, hiddenByHideLevel } from "./itemView";
import type { HideLevel } from "./itemView";
import type { Item } from "./types";

describe("answerFailureMessage", () => {
  it("reloads on 401 - the board presented no identity", () => {
    const failure = answerFailureMessage(
      401,
      JSON.stringify({
        error: {
          code: "UNAUTHORIZED",
          message: "the answerer presented no identity",
        },
      }),
    );
    expect(failure.reload).toBe(true);
    expect(failure.stale).toBe(false);
  });

  it("reloads on 403 - the board's token did not match", () => {
    const failure = answerFailureMessage(
      403,
      JSON.stringify({
        error: {
          code: "FORBIDDEN",
          message: "the answerer's identity could not be verified",
          details: { reason: "operator arm claimed without a matching board token" },
        },
      }),
    );
    expect(failure.reload).toBe(true);
    expect(failure.stale).toBe(false);
  });

  it("re-reads (not reloads) on a stale card", () => {
    const failure = answerFailureMessage(
      409,
      JSON.stringify({ error: { code: "ALREADY_ANSWERED" } }),
    );
    expect(failure.stale).toBe(true);
    expect(failure.reload).toBe(false);
  });

  it("re-reads and names the reason when the question is already over", () => {
    const failure = answerFailureMessage(
      409,
      JSON.stringify({
        error: {
          code: "QUESTION_ENDED",
          details: { reason: "question_timed_out" },
        },
      }),
    );
    expect(failure.stale).toBe(true);
    expect(failure.reload).toBe(false);
    expect(failure.text).toContain("not delivered");
    expect(failure.text).toContain("question_timed_out");
  });

  it("re-reads and names the used answer when another card holds the answer", () => {
    const failure = answerFailureMessage(
      409,
      JSON.stringify({
        error: {
          code: "QUESTION_ANSWERED_ELSEWHERE",
          details: {
            reason: "duplicate_of_delivered",
            answer: "Apply all",
          },
        },
      }),
    );
    expect(failure.stale).toBe(true);
    expect(failure.reload).toBe(false);
    expect(failure.answered).toBe(false);
    expect(failure.text).toContain("Apply all");
    expect(failure.text).toContain("duplicate_of_delivered");
    expect(failure.text).toContain("not used");
  });

  it("leaves an unrelated failure to the raw body", () => {
    const failure = answerFailureMessage(500, "boom");
    expect(failure.stale).toBe(false);
    expect(failure.reload).toBe(false);
    expect(failure.text).toContain("500");
  });
});

// The answered filter's three levels, per population. `all` (the default) hides
// EVERY answered card whatever its age: the operator's queue shows only cards
// they can answer (2026-12-21). A card answered seconds ago is the regression
// case — a grace window kept it visible for ten minutes; do not reintroduce one
// without breaking this table on purpose.
describe("hiddenByHideLevel", () => {
  const levels: HideLevel[] = ["none", "pending", "all"];
  const secondsAgo = (s: number) => new Date(Date.now() - s * 1000).toISOString();
  const cases: [string, Item, boolean[]][] = [
    ["an open unanswered card", { state: "open" } as Item, [false, false, false]],
    [
      "a store-held card answered seconds ago",
      { state: "open", answered_at: secondsAgo(5) } as Item,
      [false, true, true],
    ],
    [
      "a store-held card answered days ago",
      { state: "open", answered_at: "2026-12-12T11:00:00Z" } as Item,
      [false, true, true],
    ],
    ["a submitted record", { state: "answered" } as Item, [false, false, true]],
  ];

  it.each(cases)("filters %s by hide level", (_name, item, expected) => {
    expect(levels.map((level) => hiddenByHideLevel(item, level))).toEqual(expected);
  });
});
