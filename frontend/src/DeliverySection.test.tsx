import { render } from "@testing-library/react";
import DeliverySection from "./DeliverySection";
import type { BoardItem } from "./types";

function item(over: Record<string, unknown>): BoardItem {
  return {
    item_id: "abc",
    producer_id: "5537e816-a008-4c6a-896e-fb2b3a8d11ea",
    payload: "the question",
    state: "open",
    answered_at: new Date(Date.now() - 2000).toISOString(),
    board: {
      delivery_status: "retrying",
      delivery_reason: "composer holds text",
      pending_delivery_status: "waiting",
      pending_delivery_reason: "Waiting for composer",
      pending_delivery_reason_code: "composer_busy",
    },
    ...over,
  } as unknown as BoardItem;
}

describe("DeliverySection", () => {
  it("renders nothing when no answer awaits delivery", () => {
    const { container } = render(
      <DeliverySection
        items={[item({ board: { pending_delivery_status: "delivered" } })]}
        onChanged={() => undefined}
      />,
    );
    expect(container.querySelector("[data-delivery-section]")).toBeNull();
  });

  it("shows the card, named reason, session id and Retry", () => {
    const { container } = render(
      <DeliverySection items={[item({})]} onChanged={() => undefined} />,
    );
    const section = container.querySelector("[data-delivery-section]");
    expect(section).not.toBeNull();
    expect(section?.textContent).toContain("ANSWERS AWAITING DELIVERY");
    expect(section?.textContent).toContain("Answer saved");
    expect(section?.textContent).toContain("Waiting for composer");
    expect(section?.textContent).toContain("5537e816-a008-4c6a-896e-fb2b3a8d11ea");
    const retry = container.querySelector("[data-delivery-retry]");
    expect(retry?.textContent).toBe("Retry");
  });
});
