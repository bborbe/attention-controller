import { fireEvent, render, waitFor } from "@testing-library/react";
import { vi } from "vitest";
import DeliveryRetry from "./DeliveryRetry";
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

describe("DeliveryRetry", () => {
  it("renders nothing when no answer awaits delivery", () => {
    const { container } = render(
      <DeliveryRetry
        item={item({ board: { pending_delivery_status: "delivered" } })}
        onChanged={() => undefined}
      />,
    );
    expect(container.querySelector("[data-delivery-wait]")).toBeNull();
  });

  it("shows the named reason and Retry", () => {
    const { container } = render(
      <DeliveryRetry item={item({})} onChanged={() => undefined} />,
    );
    const line = container.querySelector("[data-delivery-wait]");
    expect(line).not.toBeNull();
    expect(line?.textContent).toContain("Waiting for composer");
    const retry = container.querySelector("[data-delivery-retry]");
    expect(retry?.textContent).toBe("Retry");
  });

  it("leaves the reason to the card's undeliverable line, keeping only Retry", () => {
    const undeliverable = { delivery_status: "failed", delivery_reason: "pane gone", undeliverable: true };
    const { container, rerender } = render(
      <DeliveryRetry item={item({ board: undeliverable })} onChanged={() => undefined} />,
    );
    expect(container.querySelector("[data-delivery-wait]")).toBeNull();
    rerender(
      <DeliveryRetry
        item={item({ board: { ...undeliverable, pending_delivery_status: "waiting" } })}
        onChanged={() => undefined}
      />,
    );
    expect(container.querySelector("[data-delivery-wait]")?.textContent).toBe("Retry");
  });

  it("retries and refreshes the board on a 200", async () => {
    retryMock.mockReset();
    retryMock.mockResolvedValue(new Response("{}", { status: 200 }));
    const onChanged = vi.fn();
    const { container } = render(
      <DeliveryRetry item={item({})} onChanged={onChanged} />,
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
      <DeliveryRetry item={item({})} onChanged={onChanged} />,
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
      <DeliveryRetry item={item({})} onChanged={onChanged} />,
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
      <DeliveryRetry
        item={item({
            board: { delivery_status: "failed", delivery_reason: "session exited" },
          })}
        onChanged={() => undefined}
      />,
    );
    expect(container.querySelector("[data-delivery-wait]")).not.toBeNull();
    expect(container.querySelector("[data-delivery-retry]")).toBeNull();
  });

  it("offers no Retry for an operator-held waiting card", () => {
    const { container } = render(
      <DeliveryRetry
        item={item({
            board: {
              delivery_status: "retrying",
              pending_delivery_status: "waiting",
              pending_delivery_reason: "Operator hold",
              pending_delivery_reason_code: "operator_hold",
            },
          })}
        onChanged={() => undefined}
      />,
    );
    expect(container.querySelector("[data-delivery-wait]")).not.toBeNull();
    expect(container.querySelector("[data-delivery-retry]")).toBeNull();
  });

  it("offers no Retry for a sent_unrecorded answer", () => {
    const { container } = render(
      <DeliveryRetry
        item={item({
            answer_delivery: "sent_unrecorded",
            board: {
              delivery_status: "retrying",
              pending_delivery_status: "waiting",
              pending_delivery_reason: "Delivery confirmation pending",
              pending_delivery_reason_code: "submission_uncertain",
            },
          })}
        onChanged={() => undefined}
      />,
    );
    expect(container.querySelector("[data-delivery-retry]")).toBeNull();
  });
});
