// App unit specs for the hidden-card switch: it renders only when it has
// something to act on, and its label names what it hides (the cards the
// operator hid with a park card's X). A switch that renders on a board with
// nothing hidden reads as broken — the defect this covers.
import { render, waitFor } from "@testing-library/react";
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
