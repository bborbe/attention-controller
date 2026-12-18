// parity.md § View filters — client-only. Each toggle must change the DOM and
// the URL (via replaceState, no navigation) and issue NO item-scoped request.
//
// The "N hidden" count renders in the controls as [data-kind-hidden] whenever
// the kind filter withholds a card.

import {
  FLEET_SESSION_ID,
  answerViaAPI,
  boardEntry,
  captureItemRequests,
  expect,
  flagViaAPI,
  getItem,
  openBoard,
  pushMessage,
  pushPermission,
  requestsFor,
  row,
  test,
} from "./support";

test("the three hide levels park the right populations and write only hide, with no request", async ({
  page,
  request,
  st,
}) => {
  // Three populations: an open card, a store-held card (answered, still open
  // because no delivery arm has read it), and a submitted record.
  const openID = await pushMessage(request, st, { payload: "e2e: open card" });
  const heldID = await pushPermission(request, st, "e2e: held card");
  const answerRes = await request.post(`${st.baseURL}/api/1.0/attention/${heldID}/answer`, {
    data: { answered_by: "e2e", decision: "allow" },
  });
  expect(answerRes.status(), `held answer failed: ${await answerRes.text()}`).toBeLessThan(300);
  const heldStored = await getItem(request, st, heldID);
  expect(heldStored.state).toBe("open");
  expect(heldStored.answered_at).toBeTruthy();
  const submittedID = await pushMessage(request, st, { payload: "e2e: submitted record" });
  await answerViaAPI(request, st, submittedID);

  await openBoard(page, st, "?producer_kind=all");

  const hideAll = page.locator('[data-hide-level="all"]');
  const hidePending = page.locator('[data-hide-level="pending"]');
  const hideNone = page.locator('[data-hide-level="none"]');
  await expect(hideAll).toHaveAttribute("aria-checked", "true");
  // Default (`hide` absent, `all`): the submitted record parks; the held card
  // stays visible — it is the operator's live answer awaiting delivery.
  await expect(row(page, openID)).toBeVisible();
  await expect(row(page, heldID)).toBeVisible();
  await expect(row(page, submittedID)).toHaveCount(0);

  const seen = captureItemRequests(page);
  const urlBefore = page.url();

  await hideNone.click();
  await expect(row(page, heldID)).toBeVisible();
  await expect(row(page, submittedID)).toBeVisible();
  await expect(hideNone).toHaveAttribute("aria-checked", "true");
  expect(new URL(page.url()).searchParams.get("hide")).toBe("none");
  // replaceState, not a navigation.
  expect(new URL(page.url()).pathname).toBe(new URL(urlBefore).pathname);

  await hidePending.click();
  await expect(row(page, heldID)).toHaveCount(0);
  await expect(row(page, submittedID)).toBeVisible();
  await expect(hidePending).toHaveAttribute("aria-checked", "true");
  expect(new URL(page.url()).searchParams.get("hide")).toBe("pending");

  await hideAll.click();
  await expect(row(page, heldID)).toBeVisible();
  await expect(row(page, submittedID)).toHaveCount(0);
  await expect(hideAll).toHaveAttribute("aria-checked", "true");
  expect(new URL(page.url()).searchParams.get("hide")).toBeNull();
  expect(requestsFor(seen, heldID)).toHaveLength(0);
  expect(requestsFor(seen, submittedID)).toHaveLength(0);
});

test("the selected hide level survives a reload", async ({ page, request, st }) => {
  const heldID = await pushPermission(request, st, "e2e: reload held card");
  const answerRes = await request.post(`${st.baseURL}/api/1.0/attention/${heldID}/answer`, {
    data: { answered_by: "e2e", decision: "allow" },
  });
  expect(answerRes.status(), `held answer failed: ${await answerRes.text()}`).toBeLessThan(300);
  const submittedID = await pushMessage(request, st, { payload: "e2e: reload submitted record" });
  await answerViaAPI(request, st, submittedID);

  await openBoard(page, st, "?producer_kind=all");
  await page.locator('[data-hide-level="pending"]').click();
  expect(new URL(page.url()).searchParams.get("hide")).toBe("pending");

  await page.reload();
  await expect(page.locator('[data-hide-level="pending"]')).toHaveAttribute("aria-checked", "true");
  await expect(row(page, heldID)).toHaveCount(0);
  await expect(row(page, submittedID)).toBeVisible();
});

test("the flag filter is independent of the hide level", async ({ page, request, st }) => {
  const itemID = await pushMessage(request, st, { payload: "e2e: flagged record" });
  await flagViaAPI(request, st, itemID);

  await openBoard(page, st, "?producer_kind=all");
  await expect(row(page, itemID)).toHaveCount(0);

  const hideAll = page.locator('[data-hide-level="all"]');
  const flagToggle = page.locator("button[data-flag-filter]");
  await expect(flagToggle).toHaveAttribute("aria-checked", "true");
  const seen = captureItemRequests(page);

  await flagToggle.click();
  await expect(row(page, itemID)).toBeVisible();
  await expect(flagToggle).toHaveAttribute("aria-checked", "false");
  expect(new URL(page.url()).searchParams.get("flags")).toBe("none");
  // The hide level is untouched by the flag switch.
  await expect(hideAll).toHaveAttribute("aria-checked", "true");
  expect(requestsFor(seen, itemID)).toHaveLength(0);

  await flagToggle.click();
  await expect(row(page, itemID)).toHaveCount(0);
  // The on-spelling is written explicitly, as the retired server-rendered page did.
  expect(new URL(page.url()).searchParams.get("flags")).toBe("flagged");
});

test("the producer-kind link switches the view and the withheld cards appear", async ({
  page,
  request,
  st,
}) => {
  const sessionItem = await pushMessage(request, st, {
    payload: "e2e: session kind",
    producer_kind: "session",
  });
  const managerItem = await pushMessage(request, st, {
    payload: "e2e: manager kind",
    producer_kind: "manager",
  });
  // The session card is a COVERED one: the harness's live Fleet Manager relays
  // it, so the managers-only view withholds it. An uncovered session card is
  // shown on that view instead — see the spec below.
  expect((await boardEntry(request, st, sessionItem)).board.uncovered).toBe(false);

  // No producer_kind param: the board defaults to manager-kind only.
  await openBoard(page, st, "");
  await expect(row(page, managerItem)).toBeVisible();
  await expect(row(page, sessionItem)).toHaveCount(0);

  const link = page.locator("[data-board-kind]");
  await expect(link).toHaveText("Show all kinds");
  await expect(link).toHaveAttribute("data-all-kinds", "false");

  await link.click();

  await expect(row(page, sessionItem)).toBeVisible();
  await expect(row(page, managerItem)).toBeVisible();
  expect(new URL(page.url()).searchParams.get("producer_kind")).toBe("all");
  await expect(page.locator("[data-board-kind]")).toHaveText("Managers only");
  await expect(page.locator("[data-board-kind]")).toHaveAttribute("data-all-kinds", "true");
});

test("an uncovered session card is shown on the managers-only view", async ({
  page,
  request,
  st,
}) => {
  // The kind filter's coverage rule: a card no live manager can
  // relay is shown whatever its kind. The Fleet Manager's own card has no
  // relaying parent, so it is uncovered.
  const uncoveredItem = await pushMessage(request, st, {
    payload: "e2e: uncovered session card",
    producer_kind: "session",
    liveness_ref: `session:${FLEET_SESSION_ID}`,
  });
  const coveredItem = await pushMessage(request, st, {
    payload: "e2e: covered session card",
    producer_kind: "session",
  });
  expect((await boardEntry(request, st, uncoveredItem)).board.uncovered).toBe(true);
  expect((await boardEntry(request, st, coveredItem)).board.uncovered).toBe(false);

  await openBoard(page, st, "");
  await expect(row(page, uncoveredItem)).toBeVisible();
  await expect(row(page, uncoveredItem)).toHaveAttribute("data-uncovered", "true");
  await expect(row(page, coveredItem)).toHaveCount(0);
});

test("the kind view reports how many cards it is withholding", async ({
  page,
  request,
  st,
}) => {
  await pushMessage(request, st, { payload: "e2e: withheld", producer_kind: "session" });
  await openBoard(page, st, "");

  // parity.md: "Producer-kind link: ... renders the 'N hidden' count when cards
  // are withheld."
  await expect(page.locator("[data-kind-hidden]")).toBeVisible();
});

test("the empty state on the all-kinds view reads 'Nothing needs attention.'", async ({
  page,
  st,
}) => {
  // An empty board is established at the read, not by emptying a store other
  // specs share: the page's only input is this one response.
  await page.route("**/api/1.0/attention/board", (route) =>
    route.fulfill({ status: 200, contentType: "application/json", body: "[]" }),
  );

  await openBoard(page, st, "?producer_kind=all");
  await expect(page.locator("p.empty")).toHaveText("Nothing needs attention.");
  await expect(page.locator("li.item")).toHaveCount(0);
});

test("the empty state on a filtered view uses the kind-aware copy", async ({ page, st }) => {
  await page.route("**/api/1.0/attention/board", (route) =>
    route.fulfill({ status: 200, contentType: "application/json", body: "[]" }),
  );

  await openBoard(page, st, "?producer_kind=manager");
  await expect(page.locator("p.empty")).toHaveText(
    "No cards of this kind need attention. The others are hidden by the kind filter above.",
  );
});
