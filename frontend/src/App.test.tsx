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
