// The "answers awaiting delivery" section sits in the page flow: however long
// the backlog, the cards below it stay visible and clickable.
//
// The backlog is added to the board read in the browser: the section renders
// from that read alone. The other specs' cards are left out of it, because the
// store is shared and an undelivered one would change the count.

import { expect, openBoard, pushMessage, row, test } from "./support";

const BACKLOG = 28;

test("a long undelivered backlog never covers a card", async ({ page, request, st }) => {
  const openID = await pushMessage(request, st, { payload: "e2e: card below the backlog" });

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

  const section = page.locator("[data-delivery-section]");
  await expect(section.locator("[data-delivery-item]")).toHaveCount(BACKLOG);

  // The list ends above the first card.
  const list = (await section.locator("ul").boundingBox())!;
  const firstCard = (await page.locator("li.item").first().boundingBox())!;
  expect(list.y + list.height).toBeLessThanOrEqual(firstCard.y);

  // Playwright's click fails when another element would receive it.
  const info = row(page, openID).locator(".info-toggle");
  await info.click();
  await expect(info).toHaveAttribute("aria-expanded", "true");

  // A row's parts are separate boxes, not run-together text.
  const first = section.locator("[data-delivery-item]").first();
  const saved = (await first.locator(".delivery-saved").boundingBox())!;
  const reason = (await first.locator(".delivery-reason").boundingBox())!;
  expect(reason.x).toBeGreaterThan(saved.x + saved.width);

  if (process.env.E2E_SCREENSHOT) await page.screenshot({ path: process.env.E2E_SCREENSHOT });
});
