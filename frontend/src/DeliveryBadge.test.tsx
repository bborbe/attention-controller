import { render } from "@testing-library/react";
import DeliveryBadge from "./DeliveryBadge";
import type { BoardItem } from "./types";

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

describe("DeliveryBadge", () => {
  it("renders nothing when no answer is retrying or failed", () => {
    const { container } = render(
      <DeliveryBadge items={[item({ board: { delivery_status: "delivered" } })]} />,
    );
    expect(container.querySelector("[data-delivery-badge]")).toBeNull();
  });

  it("shows the count, level and each card with its reason and a link", () => {
    const { container } = render(<DeliveryBadge items={[item({})]} />);
    const badge = container.querySelector("[data-delivery-badge]");
    expect(badge).not.toBeNull();
    expect(badge?.getAttribute("data-level")).toBe("failed");
    expect(container.querySelector(".delivery-badge-count")?.textContent).toBe("1");
    const entry = container.querySelector("[data-delivery-entry]");
    expect(entry?.getAttribute("data-status")).toBe("failed");
    expect(entry?.textContent).toContain("pane gone");
    expect(container.querySelector(".delivery-entry-title")?.getAttribute("href")).toContain(
      "#card-abc",
    );
  });
});
