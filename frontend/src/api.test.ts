// Unit specs for the board read's timeout: a read that never settles must not
// hold back the reads queued behind it.
import { vi } from "vitest";
import { BOARD_READ_TIMEOUT_MS, fetchBoard } from "./api";
import { createBoardLoader } from "./boardLoader";
import type { BoardItem } from "./types";

describe("fetchBoard timeout", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  const never = () => new Promise<never>(() => undefined);
  const hungReads: [string, () => Promise<Response>][] = [
    ["the response never arrives", never],
    ["the body never ends", async () => ({ ok: true, status: 200, json: never }) as unknown as Response],
  ];

  for (const [name, hung] of hungReads) {
    it(`abandons a read when ${name} and runs the queued one`, async () => {
      const signals: AbortSignal[] = [];
      const fetchStub = vi.fn((_url: string, init: { signal: AbortSignal }) => {
        signals.push(init.signal);
        return signals.length === 1 ? hung() : Promise.resolve(new Response("[]", { status: 200 }));
      });
      vi.stubGlobal("fetch", fetchStub);
      const applied: BoardItem[][] = [];
      const failures: string[] = [];
      const loader = createBoardLoader({
        read: fetchBoard,
        apply: (b) => applied.push(b),
        fail: (e) => failures.push(e.message),
      });

      loader.request();
      loader.request();
      await vi.advanceTimersByTimeAsync(BOARD_READ_TIMEOUT_MS - 1);
      expect(fetchStub).toHaveBeenCalledTimes(1);

      await vi.advanceTimersByTimeAsync(1);
      expect(signals[0].aborted).toBe(true);
      expect(failures).toEqual(["GET /api/1.0/attention/board timed out after 30s"]);
      expect(fetchStub).toHaveBeenCalledTimes(2);
      expect(applied).toEqual([[]]);
    });
  }

  it("leaves no timer behind once a read settles", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response("[]", { status: 200 })));
    await fetchBoard();
    expect(vi.getTimerCount()).toBe(0);
  });
});
