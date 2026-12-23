// An answer takes effect on the page when the store records it, not when the
// next board read lands; and answers that never arrived can be cleared from the
// header badge. Both run against the real binary: the answer and the closes
// reach its store.

import { expect, getItem, openBoard, pushMessage, row, test } from "./support";

const DAY_MS = 24 * 60 * 60 * 1000;

test("an answered card leaves the board while the board read is still running", async ({
  page,
  request,
  st,
}) => {
  const itemID = await pushMessage(request, st, { payload: "e2e: slow board, answer me" });
  let slow = false;
  let release: () => void = () => undefined;
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  await page.route("**/api/1.0/attention/board*", async (route) => {
    if (slow) await gate;
    await route.continue();
  });
  await openBoard(page, st, "?producer_kind=all");
  await expect(row(page, itemID)).toBeVisible();

  slow = true;
  await row(page, itemID).locator('[data-option="alpha"]').click();
  await row(page, itemID).getByRole("button", { name: "✓ Submit answer" }).click();

  // No board read has completed since the click.
  await expect(row(page, itemID)).toHaveCount(0);
  await expect(page.getByText("Answer sent.")).toBeVisible();
  expect((await getItem(request, st, itemID)).answer?.value).toBe("alpha");

  // Shown again on request, it is a record with nothing left to click.
  await page.locator('[data-hide-level="none"]').click();
  await expect(row(page, itemID)).toHaveAttribute("data-answered-locally", "true");
  await expect(row(page, itemID).locator("form.answer")).toHaveCount(0);
  await expect(row(page, itemID).locator(".record-answer")).toContainText("alpha");
  release();
});

test("the badge splits lost from retrying, and clears only what is clicked", async ({
  page,
  request,
  st,
}) => {
  const oldLost = await pushMessage(request, st, { payload: "e2e: lost two days ago" });
  const newLost = await pushMessage(request, st, { payload: "e2e: lost an hour ago" });
  const queued = await pushMessage(request, st, { payload: "e2e: still queued" });
  const ago = (ms: number) => new Date(Date.now() - ms).toISOString();

  // Only the delivery facts are added in the browser; the cards are real.
  await page.route("**/api/1.0/attention/board*", async (route) => {
    const response = await route.fetch();
    const items = (await response.json()) as { item_id: string; board: object }[];
    const lost = (value: string, at: string) => ({
      answer_delivery: "failed_returned",
      failed_answer: { value, reason: "session exited", answered_at: at },
    });
    const json = items.map((item) => {
      if (item.item_id === oldLost) return { ...item, ...lost("stop it", ago(2 * DAY_MS)) };
      if (item.item_id === newLost) return { ...item, ...lost("go on", ago(DAY_MS / 24)) };
      if (item.item_id === queued) {
        return {
          ...item,
          answered_at: ago(2 * DAY_MS),
          answer: { kind: "option", value: "alpha" },
          board: { ...item.board, delivery_status: "failed", pending_delivery_status: "waiting" },
        };
      }
      return item;
    });
    await route.fulfill({ response, json });
  });
  await openBoard(page, st, "?producer_kind=all");

  await page.locator("[data-delivery-badge] summary").click();
  const lostGroup = page.locator('[data-delivery-group="lost"]');
  const retryingGroup = page.locator('[data-delivery-group="retrying"]');
  await expect(lostGroup.locator("[data-delivery-entry]")).toHaveCount(2);
  await expect(lostGroup).toContainText("you answered: stop it");
  await expect(retryingGroup.locator("[data-delivery-entry]")).toHaveCount(1);
  await expect(retryingGroup).toContainText("you answered: alpha");
  if (process.env.E2E_SHOT) await page.screenshot({ path: process.env.E2E_SHOT });

  await page.locator("[data-delivery-clear-old]").click();
  await expect(lostGroup.locator("[data-delivery-entry]")).toHaveCount(1);
  expect((await getItem(request, st, oldLost)).state).toBe("closed");
  expect((await getItem(request, st, newLost)).state).toBe("open");
  expect((await getItem(request, st, queued)).state).toBe("open");

  await lostGroup.locator("[data-delivery-clear]").click();
  await expect(lostGroup).toHaveCount(0);
  expect((await getItem(request, st, newLost)).state).toBe("closed");
  await page.reload();
  await expect(row(page, newLost)).toHaveCount(0);
});
