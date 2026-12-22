// An answered card whose answer never reached its session is an ordinary board
// card: the answered filter alone hides or shows it, and nothing outside the
// card list repeats it.
//
// The undelivered cards are added to the board read in the browser, and the
// other specs' cards are left out of it, because the store is shared and an
// undelivered one would change the counts.

import { expect, openBoard, pushMessage, row, test } from "./support";

const BACKLOG = 28;

test("the answered filter alone decides whether undelivered cards show", async ({
  page,
  request,
  st,
}) => {
  const openID = await pushMessage(request, st, { payload: "e2e: open card" });

  await page.route("**/api/1.0/attention/board*", async (route) => {
    const response = await route.fetch();
    const items = (await response.json()) as { item_id: string; board: object }[];
    const template = items.find((item) => item.item_id === openID)!;
    const backlog = Array.from({ length: BACKLOG }, (_, i) => ({
      ...template,
      item_id: `e2e-undelivered-${i}`,
      answered_at: new Date().toISOString(),
      board: {
        ...template.board,
        delivery_status: "failed",
        delivery_reason: "session has no live process with a tty",
        pending_delivery_status: "waiting",
      },
    }));
    await route.fulfill({ response, json: [...backlog, template] });
  });
  await openBoard(page, st, "?producer_kind=all");
  const undelivered = page.locator("li.item[data-held='true']");

  // Hide all answered (the default): only the open card, and no other trace of
  // the backlog below the header.
  await expect(row(page, openID)).toBeVisible();
  await expect(undelivered).toHaveCount(0);
  await expect(page.locator("[data-delivery-wait]")).toHaveCount(0);
  // Playwright's click fails when another element would receive it.
  const info = row(page, openID).locator(".info-toggle");
  await info.click();
  await expect(info).toHaveAttribute("aria-expanded", "true");

  await page.locator('[data-hide-level="none"]').click();
  await expect(undelivered).toHaveCount(BACKLOG);
  const first = undelivered.first();
  await expect(first.locator("[data-delivery-wait]")).toContainText(
    "session has no live process with a tty",
  );
  await expect(first.locator("[data-delivery-retry]")).toBeVisible();

  await page.locator('[data-hide-level="pending"]').click();
  await expect(undelivered).toHaveCount(0);
  await expect(row(page, openID)).toBeVisible();
});
