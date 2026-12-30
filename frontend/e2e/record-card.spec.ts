// A card served from a session record alone: no attention-store item exists for
// its question until the operator acts on it.
import { randomUUID } from "node:crypto";
import type { APIRequestContext } from "@playwright/test";
import { expect, openBoard, pushMessage, row, SPAWNER_TOKEN, test } from "./support";
import type { State } from "./support";

async function postRecord(
  request: APIRequestContext,
  st: State,
  question: { kind: string; channel: string; text: string; options?: string[] },
): Promise<string> {
  const sessionID = randomUUID();
  const token = randomUUID();
  const bound = await request.post(`${st.baseURL}/api/1.0/attention-child-token`, {
    headers: { "X-Spawner-Token": SPAWNER_TOKEN },
    data: { session_id: sessionID, token },
  });
  expect(bound.status(), await bound.text()).toBeLessThan(300);
  const questionID = `${sessionID}:closer:1798276394.128395`;
  const res = await request.post(`${st.baseURL}/api/1.0/session-record/${sessionID}/observed`, {
    headers: { "X-Child-Token": token },
    data: {
      session_id: sessionID,
      role: "worker",
      owner: "operator",
      session_type: "tab",
      activity: "idle",
      question: { id: questionID, ...question },
    },
  });
  expect(res.status(), await res.text()).toBeLessThan(300);
  return questionID;
}

const closer = {
  kind: "closer",
  channel: "pane",
  text: "you run: reply with your answers",
  options: ["done", "not now"],
};

test("the X hides a record-only card and it stays away after a reload", async ({ page, request, st }) => {
  const neighbour = await pushMessage(request, st);
  const questionID = await postRecord(request, st, closer);
  await openBoard(page, st, "?producer_kind=all");
  const card = row(page, questionID);
  await expect(card.locator("form.answer")).toBeVisible();
  await card.locator("[data-corner-x]").click();
  await expect(card).toHaveCount(0);
  await expect(page.locator(".note")).toContainText("Hidden.");
  await page.reload();
  await expect(page.locator("#root .board-controls")).toBeVisible();
  // The board has painted its cards: the seeded neighbour is there.
  await expect(row(page, neighbour)).toBeVisible();
  await expect(page.locator("li.item", { hasText: closer.text })).toHaveCount(0);
});

test("an answer on a record-only card is recorded", async ({ page, request, st }) => {
  const questionID = await postRecord(request, st, { ...closer, text: "you run: answer me" });
  await openBoard(page, st, "?producer_kind=all");
  const card = row(page, questionID);
  await card.getByRole("radio", { name: "done" }).check();
  const posted = page.waitForResponse((res) => res.url().endsWith("/answer"));
  await card.getByRole("button", { name: "✓ Submit answer" }).click();
  const res = await posted;
  expect(res.status()).toBe(200);
  const item = (await res.json()) as { question_id?: string; answer?: { value?: string } };
  expect(item.question_id).toBe(questionID);
  expect(item.answer?.value).toBe("done");
});

test("Acknowledge hides a prompt only its pane can answer", async ({ page, request, st }) => {
  const questionID = await postRecord(request, st, {
    kind: "permission",
    channel: "pane",
    text: "Bash: a pane-only prompt",
  });
  await openBoard(page, st, "?producer_kind=all");
  const card = row(page, questionID);
  await expect(card.locator("[data-corner-x]")).toBeVisible();
  await card.getByRole("button", { name: "Acknowledge" }).click();
  await expect(card).toHaveCount(0);
  const record = await request.get(`${st.baseURL}/api/1.0/session-record/${questionID.split(":")[0]}`);
  expect(((await record.json()) as { question?: { id?: string } }).question?.id).toBe(questionID);
});

test("the X on a card the store no longer holds open re-reads the board", async ({ page, request, st }) => {
  const questionID = await postRecord(request, st, { ...closer, text: "you run: already settled" });
  await openBoard(page, st, "?producer_kind=all");
  const card = row(page, questionID);
  await expect(card).toBeVisible();
  // The store's own closer runs once a minute, so its refusal and the board it
  // leaves behind are fulfilled here; pkg/handler covers the server's half.
  await page.route("**/api/1.0/attention/board", (route) =>
    route.fulfill({ status: 200, contentType: "application/json", body: "[]" }),
  );
  await page.route("**/api/1.0/attention/*/hide", (route) =>
    route.fulfill({
      status: 409,
      contentType: "application/json",
      body: JSON.stringify({ error: { code: "ITEM_NOT_OPEN", message: "item not open" } }),
    }),
  );
  await card.locator("[data-corner-x]").click();
  await expect(card).toHaveCount(0);
  await expect(page.locator(".note")).toContainText("no longer open");
});
