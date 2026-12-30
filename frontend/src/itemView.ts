// itemView.ts — pure derivations from a board item. The server-derived half
// (jump target, navigation links, timeline, delivery outcome) arrives in
// item.board, built by pkg/handler/attention-board-row.go; this file derives the
// rest so the React card renders what the retired server-rendered board did.
import type { Answer, BoardItem, BoardView, Item } from "./types";

// isAnswered: the item is a record (answered, out of the open set).
export function isAnswered(item: Item): boolean {
  return item.state === "answered";
}

// isStoreHeld: answered but not yet delivered — still OPEN, so it stays under
// the answerable filter, but it renders as a record with no answer controls.
export function isStoreHeld(item: Item): boolean {
  return item.state === "open" && !!item.answered_at;
}

export function isDimmed(item: Item): boolean {
  return isAnswered(item) || isStoreHeld(item);
}

// HideLevel is the board's three-level answered filter. The `hide` URL
// parameter names the set that is hidden: `none` shows every card, `pending`
// hides the store-held (answered-but-undelivered) cards, and `all` (the
// default when the parameter is absent) hides every answered card — both the
// store-held and the submitted records.
export type HideLevel = "none" | "pending" | "all";

// hiddenByHideLevel reports whether the answered filter at `level` parks the
// row. `pending` hides the store-held cards; `all` (the default) hides every
// answered card, store-held and submitted alike, whatever its age — the queue
// shows only cards the operator can answer. A failed delivery surfaces through
// the delivery badge, which reads the whole feed, not through the row.
export function hiddenByHideLevel(item: Item, level: HideLevel): boolean {
  if (level === "none") return false;
  if (level === "pending") return isStoreHeld(item);
  return isDimmed(item);
}

// signatureOf is what a card's picks are bound to: the question as worded.
export function signatureOf(item: Item): string {
  return JSON.stringify([
    item.payload,
    item.options ?? null,
    item.answer_cardinality ?? null,
    item.questions ?? null,
  ]);
}

// EMPTY_VIEW is the render data of an entry the board read carried none for:
// every derived value absent, so the card renders exactly what it renders for
// an item whose provenance did not resolve.
const EMPTY_VIEW: BoardView = {
  jump_url: "",
  jump_command: "",
  no_jump: "",
  uncovered: false,
  provenance: {
    task_name: "",
    task_href: "",
    goal_name: "",
    goal_href: "",
    topic_name: "",
    topic_href: "",
    subject_name: "",
    subject_href: "",
    session_name: "",
    host: "",
    cwd: "",
    tool: "",
    pane: "",
    pane_unvalidated: false,
    unroutable: false,
  },
  timeline: [],
  delivery_status: "",
  delivery_outcome: "",
  undeliverable: false,
  delivery_reason: "",
  failed_reason: "",
  speak_enabled: false,
  risk: "",
  blast_radius: "",
  // ⚠️ Added when `make types` was regenerated: `vault_stale` is a real BoardView
  // field the checked-in types.ts predated. An entry with no render data cannot
  // know the vault is stale, so it reads false.
  vault_stale: false,
  // ⚠️ No claim awareness means no release: an entry with no board data must not
  // offer a decision the server cannot honour.
  can_release: false,
  invocation_id: "",
  // No record-derived data means no backing store item is known for the entry.
  question_backed: false,
};

// boardViewOf returns the entry's server-derived render data
// (pkg/handler/attention-board-view.go), or EMPTY_VIEW when the entry carries
// none.
export function boardViewOf(item: BoardItem): BoardView {
  return item.board ?? EMPTY_VIEW;
}

function answerText(answer: Answer): string {
  switch (answer.kind) {
    case "skip":
      return "skipped";
    case "hidden":
      return "hidden (handled elsewhere)";
    default:
      if (answer.values && answer.values.length > 0) return answer.values.join(", ");
      return answer.value ?? "";
  }
}

// recordedAnswer is the answer the operator gave, as text — "" when the item
// carries none. A reopened card's live answer fields are cleared and the
// preserved answer lives in failed_answer.value (types.ts FailedAnswer), so
// that is read first.
export function recordedAnswer(item: Item): string {
  if (item.failed_answer?.value) return item.failed_answer.value;
  if (item.answer_mechanism === "permission") {
    return item.decision ? `decision: ${item.decision}` : "";
  }
  if (item.answers && item.answers.length > 0) {
    // QuestionAnswer embeds Answer, so on the wire its fields sit flat beside
    // `question` (tygo renders the embedding as a nested `Answer` member).
    return item.answers
      .map((a) => `${a.question}: ${answerText(a as unknown as Answer)}`)
      .join(" · ");
  }
  if (item.answer) return answerText(item.answer);
  return "";
}

export function recordAnswer(item: Item): string {
  const text = recordedAnswer(item);
  if (text) return text;
  if (item.answer_mechanism === "permission") return "no decision recorded";
  return "no answer recorded";
}

export function recordClient(item: Item): string {
  const client = item.answered_client;
  if (!client) return "";
  const parts: string[] = [];
  if (client.user_agent) parts.push(client.user_agent);
  if (client.remote_addr) parts.push(`@ ${client.remote_addr}`);
  let rendered = parts.join(" ").trim();
  if (client.forwarded_for) {
    rendered = rendered
      ? `${rendered} (forwarded_for: ${client.forwarded_for})`
      : `forwarded_for: ${client.forwarded_for}`;
  }
  return rendered;
}

// isItemNotOpen reports a refusal the store gives only when the item is no
// longer open, which on the board means the rendered card is stale.
export function isItemNotOpen(status: number, body: string): boolean {
  if (status !== 409) return false;
  try {
    const envelope = JSON.parse(body) as { error?: { code?: string } } | null;
    return envelope?.error?.code === "ITEM_NOT_OPEN";
  } catch {
    return false;
  }
}

// answerFailureMessage reads the store's error envelope; a stale card (the item
// moved underneath the page) gets the operator-facing line, anything else the
// raw body.
//
// `reload` is set on a 401/403: the answer route returns those only when the
// answerer's identity could not be proved (refuseUnverified), and for the board
// that means its board token is stale or absent — a tab loaded before the
// process's token, which a page reload replaces with the current one. A stale
// card is re-read in place; a stale token needs the document reloaded.
// `answered` is set only on ALREADY_ANSWERED: the answer IS recorded, so the
// card locks at once instead of staying answerable until the board re-reads.
export function answerFailureMessage(
  status: number,
  body: string,
): { text: string; stale: boolean; reload: boolean; answered: boolean } {
  try {
    const envelope = JSON.parse(body) as {
      error?: {
        code?: string;
        details?: { closed_at?: string; reason?: string; answer?: string };
      };
    };
    const failure = envelope?.error;
    if (failure?.code === "ITEM_CLOSED") {
      const closedAt = failure.details?.closed_at ?? "";
      return {
        stale: true,
        reload: false,
        answered: false,
        text: closedAt
          ? `This item was already closed at ${closedAt} - it left the queue before this answer arrived. Returning to the queue.`
          : "This item had already left the queue before this answer arrived. Returning to the queue.",
      };
    }
    if (failure?.code === "ALREADY_ANSWERED") {
      return {
        stale: true,
        reload: false,
        answered: true,
        text: "This item was already answered. Returning to the queue to show what was recorded.",
      };
    }
    if (failure?.code === "QUESTION_ENDED") {
      const reason = failure.details?.reason ?? "";
      return {
        stale: true,
        reload: false,
        answered: false,
        text: reason
          ? `This question is already over (${reason}) - your answer was not delivered. Returning to the queue.`
          : "This question is already over - your answer was not delivered. Returning to the queue.",
      };
    }
    if (failure?.code === "QUESTION_ANSWERED_ELSEWHERE") {
      const reason = failure.details?.reason ?? "";
      const answer = failure.details?.answer ?? "";
      const detail = [answer ? `with "${answer}"` : "", reason ? `(${reason})` : ""]
        .filter(Boolean)
        .join(" ");
      return {
        stale: true,
        reload: false,
        answered: false,
        text: detail
          ? `This question was already answered on another card ${detail} - your answer was not used. Returning to the queue.`
          : "This question was already answered on another card - your answer was not used. Returning to the queue.",
      };
    }
  } catch {
    // Not an envelope: fall through to the raw body.
  }
  if (status === 401 || status === 403) {
    return {
      stale: false,
      reload: true,
      answered: false,
      text: "Your board session is out of date - reloading to reconnect.",
    };
  }
  return {
    stale: false,
    reload: false,
    answered: false,
    text: `Answer failed - HTTP ${status} - ${body}`,
  };
}
