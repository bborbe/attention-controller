// App unit specs for the hidden-card switch: it renders only when it has
// something to act on, and its label names what it hides (the cards the
// operator hid with a park card's X). A switch that renders on a board with
// nothing hidden reads as broken — the defect this covers.
import { fireEvent, render, waitFor } from "@testing-library/react";
import { vi } from "vitest";
import App from "./App";
import { boardViewOf } from "./itemView";
import type { BoardItem } from "./types";

function boardItem(itemID: string, extra: Partial<BoardItem> = {}): BoardItem {
  const base = { item_id: itemID } as BoardItem;
  return {
    ...base,
    producer_id: "e2e",
    producer_kind: "manager",
    payload: "read me",
    state: "open",
    answer_mechanism: "message",
    created_at: "2026-12-12T10:00:00Z",
    board: boardViewOf(base),
    ...extra,
  } as BoardItem;
}

function stubBoard(items: BoardItem[]) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string) => {
      if (String(url).endsWith("/board")) {
        return new Response(JSON.stringify(items), { status: 200 });
      }
      return new Response(null, { status: 204 });
    }),
  );
}

describe("App hidden-card switch", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    window.history.replaceState(null, "", "/");
  });

  it("renders no switch when nothing is hidden", async () => {
    stubBoard([boardItem("plain")]);
    const { container } = render(<App />);

    await waitFor(() => expect(container.querySelector("li.item")).not.toBeNull());
    expect(container.querySelector("[data-hidden-filter]")).toBeNull();
  });

  it("renders the switch with a label naming what it hides once a card is hidden", async () => {
    stubBoard([boardItem("hidden", { hidden_at: "2026-12-12T11:00:00Z" })]);
    const { container } = render(<App />);

    await waitFor(() => expect(container.querySelector("[data-hidden-filter]")).not.toBeNull());
    expect(container.querySelector("[data-hidden-filter] .switch-label")?.textContent).toBe(
      "Hide cards you hid",
    );
    expect(container.querySelector("[data-hidden-count]")?.textContent).toBe("1 hidden");
  });

  it("keeps the switch while hidden=none is on the URL, so a revealed board can re-hide", async () => {
    window.history.replaceState(null, "", "/?hidden=none");
    stubBoard([]);
    const { container } = render(<App />);

    await waitFor(() => expect(container.querySelector("[data-hidden-filter]")).not.toBeNull());
  });
});

// The answered filter's three levels. A board carrying one card of each
// population proves each level hides the right set: the store-held card is the
// answered-but-undelivered one (`state: open` + `answered_at`), the submitted
// card is `state: answered`.
describe("App answered hide levels", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    window.history.replaceState(null, "", "/");
  });

  const population = () => [
    boardItem("open"),
    boardItem("held", { answered_at: "2026-12-12T11:00:00Z" }),
    boardItem("submitted", { state: "answered" }),
  ];

  function visibleIDs(container: HTMLElement): string[] {
    return [...container.querySelectorAll("li.item")]
      .map((el) => el.getAttribute("data-item-id") ?? "")
      .sort();
  }

  it("renders no control when there is no answered or store-held card", async () => {
    stubBoard([boardItem("open")]);
    const { container } = render(<App />);

    await waitFor(() => expect(container.querySelector("li.item")).not.toBeNull());
    expect(container.querySelector("[data-hide-levels]")).toBeNull();
  });

  it("renders one control whose labels name what each level hides", async () => {
    stubBoard([boardItem("held", { answered_at: "2026-12-12T11:00:00Z" })]);
    const { container } = render(<App />);

    await waitFor(() => expect(container.querySelector("[data-hide-levels]")).not.toBeNull());
    const labels = [...container.querySelectorAll("[data-hide-level]")].map((el) => el.textContent);
    expect(labels).toEqual(["Hide none", "Hide undelivered", "Hide all answered"]);
    // The default level is `all` — the parameter is absent.
    expect(
      container.querySelector('[data-hide-level="all"]')?.getAttribute("aria-checked"),
    ).toBe("true");
  });

  it("offers three levels that each hide strictly more, hiding the right population", async () => {
    stubBoard(population());
    const { container } = render(<App />);
    await waitFor(() => expect(container.querySelector("li.item")).not.toBeNull());

    // Default (`hide` absent): both answered populations park.
    expect(visibleIDs(container)).toEqual(["open"]);

    // Show all: both populations return; URL spells the hidden set as none.
    fireEvent.click(container.querySelector('[data-hide-level="none"]')!);
    expect(visibleIDs(container)).toEqual(["held", "open", "submitted"]);
    expect(new URLSearchParams(window.location.search).get("hide")).toBe("none");

    // Hide undelivered: the store-held card parks, the submitted one stays.
    fireEvent.click(container.querySelector('[data-hide-level="pending"]')!);
    expect(visibleIDs(container)).toEqual(["open", "submitted"]);
    expect(new URLSearchParams(window.location.search).get("hide")).toBe("pending");

    // Hide all answered: the submitted card parks too; default clears the param.
    fireEvent.click(container.querySelector('[data-hide-level="all"]')!);
    expect(visibleIDs(container)).toEqual(["open"]);
    expect(new URLSearchParams(window.location.search).get("hide")).toBeNull();
  });

  it("hides a freshly answered card at the default level and reports its delivery failure in the badge", async () => {
    const reason = "no pane on /dev/ttys096 for session 1da93b8e";
    const answeredAt = new Date(Date.now() - 60 * 1000).toISOString();
    const failed = boardItem("just", {
      answered_at: answeredAt,
      board: {
        ...boardViewOf({ item_id: "just" } as BoardItem),
        delivery_status: "failed",
        undeliverable: true,
        delivery_reason: reason,
      },
    });
    stubBoard([failed, boardItem("open")]);
    const { container } = render(<App />);
    await waitFor(() => expect(container.querySelector("li.item")).not.toBeNull());

    // The queue shows only what can be answered; the failure is the badge's.
    expect(visibleIDs(container)).toEqual(["open"]);
    const badge = container.querySelector("[data-delivery-badge]");
    expect(badge?.getAttribute("data-level")).toBe("failed");
    const entry = container.querySelector("[data-delivery-entry]");
    expect(entry?.getAttribute("data-status")).toBe("failed");
    expect(entry?.textContent).toContain(reason);

    // Hide none brings the row back, carrying the same reason.
    fireEvent.click(container.querySelector('[data-hide-level="none"]')!);
    expect(visibleIDs(container)).toEqual(["just", "open"]);
    expect(container.querySelector(".delivery-undeliverable")?.textContent).toContain(reason);
  });

  it("restores the selected level from the URL on reload", async () => {
    window.history.replaceState(null, "", "/?hide=pending");
    stubBoard(population());
    const { container } = render(<App />);

    await waitFor(() => expect(container.querySelector("li.item")).not.toBeNull());
    expect(visibleIDs(container)).toEqual(["open", "submitted"]);
    expect(
      container.querySelector('[data-hide-level="pending"]')?.getAttribute("aria-checked"),
    ).toBe("true");
  });

  it("keeps cards hidden by flags, hidden and producer_kind hidden at every hide level", async () => {
    const flagged = boardItem("flagged", { flagged_at: "2026-12-12T11:00:00Z" });
    const hidden = boardItem("hidden", { hidden_at: "2026-12-12T11:00:00Z" });
    const otherKind = boardItem("session-kind", { producer_kind: "session" });
    const held = boardItem("held", { answered_at: "2026-12-12T11:00:00Z" });
    stubBoard([boardItem("open"), flagged, hidden, otherKind, held]);
    const { container } = render(<App />);
    await waitFor(() => expect(container.querySelector("li.item")).not.toBeNull());

    for (const level of ["none", "pending", "all"]) {
      fireEvent.click(container.querySelector(`[data-hide-level="${level}"]`)!);
      const ids = visibleIDs(container);
      expect(ids).not.toContain("flagged");
      expect(ids).not.toContain("hidden");
      expect(ids).not.toContain("session-kind");
      expect(ids).toContain("open");
    }
  });

  it("writes only hide and leaves flags, hidden and producer_kind byte-identical", async () => {
    window.history.replaceState(null, "", "/?flags=none&hidden=none&producer_kind=all");
    stubBoard(population());
    const { container } = render(<App />);
    await waitFor(() => expect(container.querySelector("li.item")).not.toBeNull());

    fireEvent.click(container.querySelector('[data-hide-level="pending"]')!);
    const params = new URLSearchParams(window.location.search);
    expect(params.get("hide")).toBe("pending");
    expect(params.get("flags")).toBe("none");
    expect(params.get("hidden")).toBe("none");
    expect(params.get("producer_kind")).toBe("all");

    fireEvent.click(container.querySelector('[data-hide-level="all"]')!);
    const after = new URLSearchParams(window.location.search);
    expect(after.get("hide")).toBeNull();
    expect(after.get("flags")).toBe("none");
    expect(after.get("hidden")).toBe("none");
    expect(after.get("producer_kind")).toBe("all");
  });
});

// The delivery badge's Clear control closes the card in the store (the same
// close the corner X sends) and the closed card stays gone after the reload.
describe("App delivery badge Clear", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    window.history.replaceState(null, "", "/");
  });

  it("closes a lost answer's card and it stays gone after the reload", async () => {
    const oldAt = new Date(Date.now() - 25 * 60 * 60 * 1000).toISOString();
    const lost = boardItem("lost-1", {
      state: "open",
      answer_delivery: "failed_returned",
      failed_answer: { value: "stop it", reason: "session exited", answered_at: oldAt },
      board: {
        ...boardViewOf({ item_id: "lost-1" } as BoardItem),
        delivery_status: "never_attempted",
        failed_reason: "session exited",
      },
    });
    const open = boardItem("open-1");
    let items: BoardItem[] = [lost, open];
    const closed: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        const u = String(url);
        if (u.endsWith("/board")) return new Response(JSON.stringify(items), { status: 200 });
        if (u.endsWith("/close")) {
          closed.push(u);
          const id = u.split("/").slice(-2)[0];
          items = items.filter((it) => it.item_id !== id);
          return new Response("{}", { status: 200 });
        }
        return new Response(null, { status: 204 });
      }),
    );
    const { container } = render(<App />);
    await waitFor(() => expect(container.querySelector("[data-delivery-entry]")).not.toBeNull());

    // The lost entry shows the recorded answer from failed_answer.value.
    expect(
      container.querySelector('[data-delivery-group="lost"] [data-delivery-answer]')?.textContent,
    ).toContain("stop it");
    expect(container.querySelector('li.item[data-item-id="lost-1"]')).not.toBeNull();

    fireEvent.click(container.querySelector("[data-delivery-clear]")!);
    await waitFor(() => expect(container.querySelector("[data-delivery-entry]")).toBeNull());
    expect(closed).toEqual(["/api/1.0/attention/lost-1/close"]);
    // The reloaded board no longer carries the card.
    expect(container.querySelector('li.item[data-item-id="lost-1"]')).toBeNull();
    expect(container.querySelector('li.item[data-item-id="open-1"]')).not.toBeNull();
  });
});

// An answer recorded by this page must take effect before the next board read
// lands, whatever that read's age, and a genuine reopen must undo it.
describe("App local answer lock", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    window.history.replaceState(null, "", "/");
  });

  const runIt = [{ label: "run it", recommended: false, exclusive: false }];
  const failedBefore = (at: string) => ({
    answer_delivery: "failed_returned" as const,
    failed_answer: { value: "run it", reason: "pane gone", answered_at: at },
  });

  // stubSlowBoard answers the first board read at once and holds every later one
  // until released, each with the items current at its release.
  function stubSlowBoard(first: BoardItem[]) {
    const pending: ((items: BoardItem[]) => void)[] = [];
    const answers: string[] = [];
    let reads = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        const u = String(url);
        if (u.endsWith("/board")) {
          reads += 1;
          if (reads === 1) return new Response(JSON.stringify(first), { status: 200 });
          const items = await new Promise<BoardItem[]>((resolve) => pending.push(resolve));
          return new Response(JSON.stringify(items), { status: 200 });
        }
        if (u.endsWith("/answer")) answers.push(u);
        return new Response("{}", { status: 200 });
      }),
    );
    return { pending, answers };
  }

  function answerCard(container: HTMLElement) {
    fireEvent.click(container.querySelector('[data-option="run it"]')!);
    fireEvent.click(container.querySelector('button[value="send"]')!);
  }

  it("hides an answered card under Hide all answered before the board re-read lands", async () => {
    const { pending, answers } = stubSlowBoard([boardItem("hide-now", { options: runIt })]);
    const { container } = render(<App />);
    await waitFor(() => expect(container.querySelector("form.answer")).not.toBeNull());
    answerCard(container);

    await waitFor(() => expect(container.querySelector("li.item")).toBeNull());
    // The re-read is still outstanding, and the operator still sees the outcome.
    await waitFor(() => expect(pending).toHaveLength(1));
    expect(container.textContent).toContain("Answer sent.");
    expect(answers).toHaveLength(1);
  });

  it("shows the answered card locked under Hide none", async () => {
    window.history.replaceState(null, "", "/?hide=none");
    stubSlowBoard([boardItem("lock-shown", { options: runIt })]);
    const { container } = render(<App />);
    await waitFor(() => expect(container.querySelector("form.answer")).not.toBeNull());
    answerCard(container);

    await waitFor(() =>
      expect(container.querySelector("li.item")?.getAttribute("data-answered-locally")).toBe("true"),
    );
    expect(container.querySelector("form.answer")).toBeNull();
  });

  it("offers the card again when a later board read shows it reopened", async () => {
    const { pending } = stubSlowBoard([boardItem("reopen-1", { options: runIt })]);
    const { container } = render(<App />);
    await waitFor(() => expect(container.querySelector("form.answer")).not.toBeNull());
    answerCard(container);
    await waitFor(() => expect(container.querySelector("li.item")).toBeNull());

    await waitFor(() => expect(pending).toHaveLength(1));
    pending[0]([
      boardItem("reopen-1", { options: runIt, ...failedBefore(new Date().toISOString()) }),
    ]);
    await waitFor(() => expect(container.querySelector("form.answer")).not.toBeNull());
  });

  it("stays answered when a read begun before the answer lands after it, even on a card that failed before", async () => {
    const card = boardItem("again-1", { options: runIt, ...failedBefore("2026-12-23T09:00:00Z") });
    // Clearing the other lost card starts a board read before the answer.
    const other = boardItem("other-1", { ...failedBefore("2026-12-23T09:00:00Z") });
    const { pending } = stubSlowBoard([card, other]);
    const { container } = render(<App />);
    await waitFor(() => expect(container.querySelector("form.answer")).not.toBeNull());
    fireEvent.click(container.querySelectorAll("[data-delivery-clear]")[1]);
    await waitFor(() => expect(pending).toHaveLength(1));
    answerCard(container);
    await waitFor(() =>
      expect(container.querySelector('li.item[data-item-id="again-1"]')).toBeNull(),
    );

    pending[0]([card]);
    // The trailing read starts once the old one has been applied.
    await waitFor(() => expect(pending).toHaveLength(2));
    expect(container.querySelector('li.item[data-item-id="other-1"]')).toBeNull();
    expect(container.querySelector('li.item[data-item-id="again-1"]')).toBeNull();
  });
});

describe("App stale board", () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  // A session-record card, the shape whose corner X hides.
  const recordCard = (itemID: string) =>
    boardItem(itemID, {
      board: {
        ...boardViewOf({ item_id: itemID } as BoardItem),
        question_channel: "pane",
        question_kind: "closer",
        activity: "busy",
      },
    });

  it("drops a card the store already closed when its X is clicked", async () => {
    let reads = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        const u = String(url);
        if (u.endsWith("/board")) {
          reads += 1;
          return new Response(JSON.stringify(reads === 1 ? [recordCard("gone")] : []), { status: 200 });
        }
        if (u.endsWith("/hide")) {
          return new Response(JSON.stringify({ error: { code: "ITEM_NOT_OPEN" } }), { status: 409 });
        }
        return new Response("{}", { status: 200 });
      }),
    );
    const { container } = render(<App />);
    await waitFor(() => expect(container.querySelector("[data-corner-x]")).not.toBeNull());
    fireEvent.click(container.querySelector("[data-corner-x]")!);

    await waitFor(() => expect(container.querySelector("li.item")).toBeNull());
    expect(reads).toBe(2);
    expect(container.textContent).toContain("no longer open");
  });

  it("keeps the card and names the failure when the hide fails for another reason", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        const u = String(url);
        if (u.endsWith("/board")) return new Response(JSON.stringify([recordCard("kept")]), { status: 200 });
        if (u.endsWith("/hide")) return new Response("boom", { status: 500 });
        return new Response("{}", { status: 200 });
      }),
    );
    const { container } = render(<App />);
    await waitFor(() => expect(container.querySelector("[data-corner-x]")).not.toBeNull());
    fireEvent.click(container.querySelector("[data-corner-x]")!);

    await waitFor(() => expect(container.textContent).toContain("Hide failed - HTTP 500 - boom"));
    expect(container.querySelector("li.item")).not.toBeNull();
  });
});
