// answerFailureMessage decides how the board reacts to a failed answer: re-read
// the queue for a stale card, reload the document for a stale board token.
import { describe, expect, it } from "vitest";
import { answerFailureMessage } from "./itemView";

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
