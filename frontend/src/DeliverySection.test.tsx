import { fireEvent, render, waitFor } from "@testing-library/react";
import { vi } from "vitest";
import DeliverySection from "./DeliverySection";
import { retryDelivery } from "./api";
import type { BoardItem } from "./types";

vi.mock("./api", () => ({ retryDelivery: vi.fn() }));
const retryMock = vi.mocked(retryDelivery);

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

  it("retries and refreshes the board on a 200", async () => {
    retryMock.mockReset();
    retryMock.mockResolvedValue(new Response("{}", { status: 200 }));
    const onChanged = vi.fn();
    const { container } = render(
      <DeliverySection items={[item({})]} onChanged={onChanged} />,
    );
    fireEvent.click(container.querySelector("[data-delivery-retry]") as Element);
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(container.querySelector("[data-delivery-refusal]")).toBeNull();
  });

  it("shows the refusal reason and does not refresh on a non-200", async () => {
    retryMock.mockReset();
    retryMock.mockResolvedValue(
      new Response(
        JSON.stringify({
          error: {
            code: "VALIDATION_ERROR",
            message: "answer expired",
            details: { reason: "answer expired" },
          },
        }),
        { status: 409 },
      ),
    );
    const onChanged = vi.fn();
    const { container } = render(
      <DeliverySection items={[item({})]} onChanged={onChanged} />,
    );
    fireEvent.click(container.querySelector("[data-delivery-retry]") as Element);
    await waitFor(() =>
      expect(container.querySelector("[data-delivery-refusal]")?.textContent).toContain(
        "answer expired",
      ),
    );
    expect(onChanged).not.toHaveBeenCalled();
  });

  it("shows the error message when the retry request fails", async () => {
    retryMock.mockReset();
    retryMock.mockRejectedValue(new Error("network down"));
    const onChanged = vi.fn();
    const { container } = render(
      <DeliverySection items={[item({})]} onChanged={onChanged} />,
    );
    fireEvent.click(container.querySelector("[data-delivery-retry]") as Element);
    await waitFor(() =>
      expect(container.querySelector("[data-delivery-refusal]")?.textContent).toContain(
        "network down",
      ),
    );
    expect(onChanged).not.toHaveBeenCalled();
  });

  it("offers no Retry for a pre-existing backlog card with no pending entry", () => {
    const { container } = render(
      <DeliverySection
        items={[
          item({
            board: { delivery_status: "failed", delivery_reason: "session exited" },
          }),
        ]}
        onChanged={() => undefined}
      />,
    );
    expect(container.querySelector("[data-delivery-item]")).not.toBeNull();
    expect(container.querySelector("[data-delivery-retry]")).toBeNull();
  });

  it("offers no Retry for an operator-held waiting card", () => {
    const { container } = render(
      <DeliverySection
        items={[
          item({
            board: {
              delivery_status: "retrying",
              pending_delivery_status: "waiting",
              pending_delivery_reason: "Operator hold",
              pending_delivery_reason_code: "operator_hold",
            },
          }),
        ]}
        onChanged={() => undefined}
      />,
    );
    expect(container.querySelector("[data-delivery-item]")).not.toBeNull();
    expect(container.querySelector("[data-delivery-retry]")).toBeNull();
  });

  it("offers no Retry for a sent_unrecorded answer", () => {
    const { container } = render(
      <DeliverySection
        items={[
          item({
            answer_delivery: "sent_unrecorded",
            board: {
              delivery_status: "retrying",
              pending_delivery_status: "waiting",
              pending_delivery_reason: "Delivery confirmation pending",
              pending_delivery_reason_code: "submission_uncertain",
            },
          }),
        ]}
        onChanged={() => undefined}
      />,
    );
    expect(container.querySelector("[data-delivery-retry]")).toBeNull();
  });
});
