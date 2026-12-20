// answerFailureMessage decides how the board reacts to a failed answer: re-read
// the queue for a stale card, reload the document for a stale board token.
import { describe, expect, it } from "vitest";
import {
  JUST_ANSWERED_MS,
  answerFailureMessage,
  hiddenByHideLevel,
  isJustAnswered,
} from "./itemView";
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

  it("leaves an unrelated failure to the raw body", () => {
    const failure = answerFailureMessage(500, "boom");
    expect(failure.stale).toBe(false);
    expect(failure.reload).toBe(false);
    expect(failure.text).toContain("500");
  });
});

// The scoped "just-answered card stays visible" exception under the default hide
// level: a card the operator just answered whose answer has not been delivered
// yet stays on the board with its reason; a stale held card stays hidden.
describe("hiddenByHideLevel just-answered exception", () => {
  const NOW = new Date("2026-12-20T22:00:00Z").getTime();
  const held = (answeredAt: string): Item =>
    ({ state: "open", answered_at: answeredAt }) as Item;

  it("keeps a just-answered store-held card visible under the default level", () => {
    const item = held(new Date(NOW - 2 * 60 * 1000).toISOString());
    expect(isJustAnswered(item, NOW)).toBe(true);
    expect(hiddenByHideLevel(item, "all", NOW)).toBe(false);
  });

  it("hides a stale store-held card again under the default level", () => {
    const item = held(new Date(NOW - JUST_ANSWERED_MS - 1000).toISOString());
    expect(isJustAnswered(item, NOW)).toBe(false);
    expect(hiddenByHideLevel(item, "all", NOW)).toBe(true);
  });

  it("still hides the just-answered card under the pending level", () => {
    const item = held(new Date(NOW - 2 * 60 * 1000).toISOString());
    expect(hiddenByHideLevel(item, "pending", NOW)).toBe(true);
  });

  it("shows the just-answered card under none", () => {
    const item = held(new Date(NOW - 2 * 60 * 1000).toISOString());
    expect(hiddenByHideLevel(item, "none", NOW)).toBe(false);
  });

  it("hides a just-answered submitted record (state answered)", () => {
    const item = { state: "answered", answered_at: new Date(NOW - 60 * 1000).toISOString() } as Item;
    expect(isJustAnswered(item, NOW)).toBe(false);
    expect(hiddenByHideLevel(item, "all", NOW)).toBe(true);
  });

  it("treats a future answered_at as not just-answered", () => {
    const item = held(new Date(NOW + 60 * 1000).toISOString());
    expect(isJustAnswered(item, NOW)).toBe(false);
  });
});
