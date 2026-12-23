import { act, fireEvent, render, waitFor } from "@testing-library/react";
import { vi } from "vitest";
import DeliveryBadge from "./DeliveryBadge";
import type { BoardItem } from "./types";

const HOUR_MS = 60 * 60 * 1000;
const DAY_MS = 24 * HOUR_MS;

function item(over: Record<string, unknown>): BoardItem {
  return {
    item_id: "abc",
    payload: "the question",
    state: "answered",
    answered_at: new Date(Date.now() - 2000).toISOString(),
    board: { delivery_status: "failed", delivery_reason: "pane gone", failed_reason: "" },
    ...over,
  } as unknown as BoardItem;
}

// A reopened (failed) card in the real shape the store writes: state open, the
// live answer fields cleared, the preserved answer in failed_answer.value.
function reopened(over: Record<string, unknown>): BoardItem {
  return item({
    state: "open",
    answered_at: undefined,
    answer_delivery: "failed_returned",
    failed_answer: {
      value: "stop it",
      reason: "session exited",
      answered_at: new Date(Date.now() - 5 * 1000).toISOString(),
    },
    board: { delivery_status: "never_attempted", delivery_reason: "", failed_reason: "session exited" },
    ...over,
  });
}

// A retrying (store-held) card: open + answered_at, the live answer present.
function retrying(over: Record<string, unknown>): BoardItem {
  return item({
    state: "open",
    answer: { kind: "option", value: "run it" },
    board: { delivery_status: "retrying", delivery_reason: "waiting for idle", failed_reason: "" },
    ...over,
  });
}

describe("DeliveryBadge", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  it("renders nothing when no answer is retrying or failed", () => {
    const { container } = render(
      <DeliveryBadge
        items={[item({ board: { delivery_status: "delivered" } })]}
        onChanged={() => undefined}
      />,
    );
    expect(container.querySelector("[data-delivery-badge]")).toBeNull();
  });

  it("shows the count, level and each card with its reason and a link", () => {
    const { container } = render(<DeliveryBadge items={[item({})]} onChanged={() => undefined} />);
    const badge = container.querySelector("[data-delivery-badge]");
    expect(badge).not.toBeNull();
    expect(badge?.getAttribute("data-level")).toBe("failed");
    expect(container.querySelector(".delivery-badge-count")?.textContent).toBe("1");
    const entry = container.querySelector("[data-delivery-entry]");
    expect(entry?.getAttribute("data-status")).toBe("failed");
    expect(entry?.textContent).toContain("pane gone");
    // The link must both jump to the card AND turn the hide-answered filter
    // off — an absent `hide` reads as hide-on, so the linked card would not
    // render and the anchor would have no target.
    const href = container.querySelector(".delivery-entry-title")?.getAttribute("href") ?? "";
    expect(href).toContain("#card-abc");
    expect(href).toContain("hide=none");
  });

  it("lists retrying answers separately from lost ones, each with its recorded answer", () => {
    const items = [
      retrying({ item_id: "r1", payload: "still trying" }),
      reopened({ item_id: "l1", payload: "gave up" }),
    ];
    const { container } = render(<DeliveryBadge items={items} onChanged={() => undefined} />);

    const retryingGroup = container.querySelector('[data-delivery-group="retrying"]');
    const lostGroup = container.querySelector('[data-delivery-group="lost"]');
    expect(retryingGroup).not.toBeNull();
    expect(lostGroup).not.toBeNull();

    // The retrying entry reads the live answer field; the lost (reopened)
    // entry reads failed_answer.value — its live answer fields are cleared.
    const retryingEntry = retryingGroup!.querySelector("[data-delivery-entry]")!;
    expect(retryingEntry.querySelector(".delivery-entry-title")?.textContent).toBe("still trying");
    expect(retryingEntry.querySelector("[data-delivery-answer]")?.textContent).toContain("run it");
    expect(retryingEntry.querySelector(".delivery-entry-status")?.textContent).toBe("retrying");

    const lostEntry = lostGroup!.querySelector("[data-delivery-entry]")!;
    expect(lostEntry.querySelector(".delivery-entry-title")?.textContent).toBe("gave up");
    expect(lostEntry.querySelector("[data-delivery-answer]")?.textContent).toContain("stop it");
    expect(lostEntry.querySelector(".delivery-entry-status")?.textContent).toBe("lost");
  });

  it("shows 'answer not recorded' on an entry whose card carries no answer", () => {
    const items = [
      item({
        item_id: "noans",
        state: "open",
        answered_at: undefined,
        answer_delivery: "failed_closed",
        board: { delivery_status: "never_attempted", delivery_reason: "", failed_reason: "" },
      }),
    ];
    const { container } = render(<DeliveryBadge items={items} onChanged={() => undefined} />);
    expect(container.querySelector("[data-delivery-answer]")?.textContent).toBe("answer not recorded");
  });

  it("offers Clear on every entry and Clear all older than 24 h only for lost entries older than 24 h, and clears nothing before a click", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const oldAt = new Date(Date.now() - DAY_MS - HOUR_MS).toISOString();
    const youngAt = new Date(Date.now() - HOUR_MS).toISOString();
    const items = [
      reopened({
        item_id: "old-lost",
        payload: "old lost",
        failed_answer: { value: "stop it", reason: "session exited", answered_at: oldAt },
      }),
      reopened({
        item_id: "young-lost",
        payload: "young lost",
        failed_answer: { value: "go on", reason: "session exited", answered_at: youngAt },
      }),
      // A retrying answer older than 24 h: the bulk Clear must never touch it.
      retrying({
        item_id: "old-retrying",
        payload: "old retrying",
        answered_at: oldAt,
      }),
    ];
    const closed: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        closed.push(String(url));
        return new Response("{}", { status: 200 });
      }),
    );
    const onChanged = vi.fn();
    const { container } = render(<DeliveryBadge items={items} onChanged={onChanged} />);

    // Every entry carries a Clear control.
    expect(container.querySelectorAll("[data-delivery-clear]")).toHaveLength(3);
    // The bulk control counts only the lost entry older than 24 h.
    expect(container.querySelector("[data-delivery-clear-old]")?.textContent).toContain("(1)");

    // Nothing is cleared automatically: the age tick only re-renders.
    await act(async () => {
      vi.advanceTimersByTime(60 * 1000);
    });
    expect(container.querySelectorAll("[data-delivery-entry]")).toHaveLength(3);
    expect(closed).toHaveLength(0);

    // Per-entry Clear removes only that entry's card (young-lost, the second
    // lost entry in the lost group).
    const lostEntries = container.querySelectorAll('[data-delivery-group="lost"] [data-delivery-entry]');
    fireEvent.click(lostEntries[1].querySelector("[data-delivery-clear]")!);
    await waitFor(() => expect(closed).toEqual(["/api/1.0/attention/young-lost/close"]));
    expect(onChanged).toHaveBeenCalledTimes(1);

    // "Clear all older than 24 h" closes only the old lost entry — never the
    // retrying one, even though it is older than 24 h.
    closed.length = 0;
    fireEvent.click(container.querySelector("[data-delivery-clear-old]")!);
    await waitFor(() => expect(closed).toEqual(["/api/1.0/attention/old-lost/close"]));
    expect(onChanged).toHaveBeenCalledTimes(2);
  });

  it("sends the same close body the card's corner X sends", async () => {
    const bodies: unknown[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (_url: string, init?: RequestInit) => {
        bodies.push(JSON.parse(String(init?.body ?? "{}")));
        return new Response("{}", { status: 200 });
      }),
    );
    const { container } = render(
      <DeliveryBadge items={[reopened({ item_id: "one" })]} onChanged={() => undefined} />,
    );
    fireEvent.click(container.querySelector("[data-delivery-clear]")!);
    await waitFor(() => expect(bodies).toHaveLength(1));
    expect(bodies[0]).toMatchObject({ answered_by: "attention-board" });
  });

  it("names the lost and retrying counts in the header", () => {
    const { container } = render(
      <DeliveryBadge
        items={[reopened({ item_id: "l1" }), retrying({ item_id: "r1" })]}
        onChanged={() => undefined}
      />,
    );
    expect(container.querySelector(".delivery-badge-label")?.textContent).toBe(
      "not delivered: 1 lost, 1 retrying",
    );
  });

  it("keeps clearing the remaining cards when one close cannot be sent", async () => {
    const oldAt = new Date(Date.now() - DAY_MS - HOUR_MS).toISOString();
    const lost = (id: string) =>
      reopened({ item_id: id, failed_answer: { value: "x", reason: "gone", answered_at: oldAt } });
    const closed: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        if (String(url).includes("/one/")) throw new TypeError("network down");
        closed.push(String(url));
        return new Response("{}", { status: 200 });
      }),
    );
    const onChanged = vi.fn();
    const { container } = render(
      <DeliveryBadge items={[lost("one"), lost("two")]} onChanged={onChanged} />,
    );
    fireEvent.click(container.querySelector("[data-delivery-clear-old]")!);
    await waitFor(() => expect(onChanged).toHaveBeenCalledTimes(1));
    expect(closed).toEqual(["/api/1.0/attention/two/close"]);
    expect(container.querySelector("[data-delivery-refusal]")?.textContent).toContain("1 of 2");
  });
});
