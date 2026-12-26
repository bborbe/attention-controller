// Card unit specs for the server-derived render data the board JSON carries.
import { fireEvent, render, waitFor } from "@testing-library/react";
import { vi } from "vitest";
import Card from "./Card";
import { boardViewOf } from "./itemView";
import type { BoardItem } from "./types";

function boardItem(itemID: string, speakEnabled: boolean): BoardItem {
  const base = { item_id: itemID } as BoardItem;
  return {
    ...base,
    producer_id: "e2e",
    producer_kind: "session",
    payload: "read me",
    state: "open",
    answer_mechanism: "message",
    created_at: "2026-11-28T10:00:00Z",
    board: { ...boardViewOf(base), speak_enabled: speakEnabled },
  } as BoardItem;
}

function renderCard(item: BoardItem) {
  return render(
    <ul>
      <Card item={item} onChanged={() => undefined} onDecide={() => undefined} onClosed={() => undefined} />
    </ul>,
  );
}

describe("Card read-aloud control", () => {
  it("renders no read-aloud control when the server runs without a tts URL", () => {
    const { container } = renderCard(boardItem("speak-off", false));
    expect(container.querySelector("li.item")).not.toBeNull();
    expect(container.querySelector("[data-speak]")).toBeNull();
  });

  it("renders the read-aloud control when a tts server is configured", () => {
    const { container } = renderCard(boardItem("speak-on", true));
    expect(container.querySelector("[data-speak]")).not.toBeNull();
  });
});

// stubFetch answers /speak with a message id and /cancel with cancelStatus,
// recording every request body by verb.
function stubFetch(cancelStatus: number) {
  const bodies: Record<string, unknown> = {};
  const mock = vi.fn(async (url: string, init?: RequestInit) => {
    const verb = url.split("/").pop() ?? "";
    if (init?.body) bodies[verb] = JSON.parse(String(init.body));
    if (verb === "speak") {
      return new Response('{"message_id":"tts-msg-1"}', { status: 200 });
    }
    if (verb === "cancel") {
      return new Response("{}", { status: cancelStatus });
    }
    return new Response(null, { status: 204 });
  });
  vi.stubGlobal("fetch", mock);
  return bodies;
}

describe("Card read-aloud stop", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("stops by the message id /speak returned", async () => {
    const bodies = stubFetch(200);
    const { container } = renderCard(boardItem("stop-ok", true));
    const button = container.querySelector("[data-speak]")!;

    fireEvent.click(button);
    await waitFor(() => expect(button.getAttribute("aria-pressed")).toBe("true"));

    fireEvent.click(button);
    await waitFor(() => expect(button.getAttribute("aria-pressed")).toBe("false"));
    expect(bodies.cancel).toEqual({ message_id: "tts-msg-1" });
  });

  it("keeps speaking and shows a failure when the stop is refused", async () => {
    const bodies = stubFetch(502);
    const { container } = renderCard(boardItem("stop-fail", true));
    const button = container.querySelector("[data-speak]")!;

    fireEvent.click(button);
    await waitFor(() => expect(button.getAttribute("aria-pressed")).toBe("true"));

    fireEvent.click(button);
    await waitFor(() =>
      expect(container.querySelector(".note.failed")?.textContent).toBe("Stop reading failed - HTTP 502"),
    );
    expect(button.getAttribute("aria-pressed")).toBe("true");
    expect(bodies.cancel).toEqual({ message_id: "tts-msg-1" });
  });
});

// A card whose declared risk and server-derived risk differ, plus an optional
// blast radius, so the styling tests can tell which field the card read.
function riskItem(
  itemID: string,
  declaredRisk: string | undefined,
  derivedRisk: string,
  blastRadius = "",
): BoardItem {
  const base = { item_id: itemID } as BoardItem;
  return {
    ...base,
    producer_id: "e2e",
    producer_kind: "session",
    payload: "move `vg0/data` from `hell` to `nuke-dev`",
    state: "open",
    answer_mechanism: "message",
    risk: declaredRisk,
    created_at: "2026-11-28T10:00:00Z",
    board: { ...boardViewOf(base), risk: derivedRisk, blast_radius: blastRadius },
  } as BoardItem;
}

describe("Card risk styling", () => {
  it("styles the risk band from the derived level, not the declaration", () => {
    // The declaration says routine; the board's derivation raised it. The band
    // must follow the derived level — the whole point of RiskOf.
    const { container } = renderCard(riskItem("derived", "routine", "risk"));
    const row = container.querySelector("li.item")!;
    expect(row.classList.contains("risk-risk")).toBe(true);
    expect(row.classList.contains("risk-routine")).toBe(false);
    expect(row.getAttribute("data-risk")).toBe("risk");
  });

  it("falls back to the declared level when the board carries none", () => {
    const { container } = renderCard(riskItem("declared", "risk", ""));
    const row = container.querySelector("li.item")!;
    expect(row.classList.contains("risk-risk")).toBe(true);
    expect(row.getAttribute("data-risk")).toBe("risk");
  });

  it("renders a blast radius from the board with its data attribute", () => {
    const blast = "Blast radius: irreversible infrastructure change.";
    const { container } = renderCard(riskItem("blast", "routine", "risk", blast));
    const row = container.querySelector("li.item")!;
    expect(row.getAttribute("data-blast-radius")).toBe(blast);
    const line = container.querySelector(".blast-radius[data-blast-radius-text]")!;
    expect(line).not.toBeNull();
    expect(line.textContent).toBe(blast);
  });

  it("renders no blast radius for a routine card", () => {
    const { container } = renderCard(riskItem("no-blast", "routine", "decision"));
    const row = container.querySelector("li.item")!;
    expect(row.hasAttribute("data-blast-radius")).toBe(false);
    expect(container.querySelector("[data-blast-radius-text]")).toBeNull();
  });
});

describe("Card body text", () => {
  it("renders a markdown link in the payload as an anchor", () => {
    const base = { item_id: "link" } as BoardItem;
    const item = {
      ...base,
      producer_id: "e2e",
      producer_kind: "session",
      payload: "jump to [pane 87](http://127.0.0.1:1337/jump?pane=87&t=x)",
      state: "open",
      answer_mechanism: "message",
      created_at: "2026-11-28T10:00:00Z",
      board: boardViewOf(base),
    } as BoardItem;
    const { container } = renderCard(item);
    const anchor = container.querySelector("li.item .card-title a")!;
    expect(anchor).not.toBeNull();
    expect(anchor.getAttribute("href")).toBe("http://127.0.0.1:1337/jump?pane=87&t=x");
    expect(anchor.textContent).toBe("pane 87");
    expect(anchor.getAttribute("target")).toBe("_blank");
    expect(anchor.getAttribute("rel")).toBe("noopener noreferrer");
  });
});

// ⚠️ The board must offer Allow/Deny only where the answer can reach
// the prompt. A permission card with no live invocation gets no answer control
// and says where the answer belongs instead.
function permissionItem(
  itemID: string,
  canRelease: boolean,
  invocationID: string,
  jumpUrl = "",
  jumpCommand = "",
): BoardItem {
  const base = { item_id: itemID } as BoardItem;
  return {
    ...base,
    producer_id: "e2e",
    producer_kind: "session",
    payload: "deploy prod?",
    state: "open",
    answer_mechanism: "permission",
    created_at: "2026-11-28T10:00:00Z",
    board: {
      ...boardViewOf(base),
      can_release: canRelease,
      invocation_id: invocationID,
      jump_url: jumpUrl,
      jump_command: jumpCommand,
    },
  } as BoardItem;
}

describe("Card permission release gate", () => {
  it("offers Allow and Deny while a live invocation holds the card", () => {
    const { container } = renderCard(permissionItem("gate-live", true, "inv-1"));
    expect(container.querySelector('[data-decision="allow"]')).not.toBeNull();
    expect(container.querySelector('[data-decision="deny"]')).not.toBeNull();
    expect(container.querySelector("[data-pane-answer]")).toBeNull();
  });

  // ⚠️ A headless worker has no pane and no keystroke channel: its wrapper owns
  // stdin, so the server sends can_release true with an EMPTY invocation id. The
  // control must render and the click must carry that empty id — rendering
  // "answer in the pane" here is the dead end measured on card 92d1eda6.
  it("offers Allow and Deny for a headless card with no invocation", () => {
    const onDecide = vi.fn();
    const item = permissionItem("gate-headless", true, "");
    const { container } = render(
      <ul>
        <Card item={item} onChanged={() => undefined} onDecide={onDecide} onClosed={() => undefined} />
      </ul>,
    );
    expect(container.querySelector('[data-decision="allow"]')).not.toBeNull();
    expect(container.querySelector('[data-decision="deny"]')).not.toBeNull();
    expect(container.querySelector("[data-pane-answer]")).toBeNull();
    fireEvent.click(container.querySelector('[data-decision="allow"]')!);
    expect(onDecide).toHaveBeenCalledWith("gate-headless", "allow", "");
  });

  // ⚠️ SC2 probe shape: assert the row's OWN subtree is present and non-empty
  // FIRST, so a render that produced nothing cannot pass the "no control"
  // assertion. Then SC3: the same row tells the operator to answer in the pane and
  // carries the jump link that resolves to the session's pane.
  it("renders the row, and no decision control, when the board cannot release the prompt", () => {
    const { container } = renderCard(
      permissionItem("gate-idle", false, "", "/jump/gate-idle", "/supervisor:jump 693"),
    );
    const row = container.querySelector("li.item");
    expect(row).not.toBeNull();
    expect((row?.textContent ?? "").trim().length).toBeGreaterThan(0);
    expect(row?.querySelector("button[data-decision]")).toBeNull();
    expect(row?.querySelector("[data-pane-answer]")?.textContent).toContain("in the pane");
    expect(row?.querySelector(".jump")?.textContent).toContain("/supervisor:jump 693");
  });

  it("sends the invocation the operator saw with the decision", () => {
    const onDecide = vi.fn();
    const item = permissionItem("gate-live", true, "inv-1");
    const { container } = render(
      <ul>
        <Card item={item} onChanged={() => undefined} onDecide={onDecide} onClosed={() => undefined} />
      </ul>,
    );
    fireEvent.click(container.querySelector('[data-decision="allow"]')!);
    expect(onDecide).toHaveBeenCalledWith("gate-live", "allow", "inv-1");
  });

  it("sends Deny, not a close, when the X is clicked on a live permission card", () => {
    const onDecide = vi.fn();
    const item = permissionItem("gate-live", true, "inv-1");
    const { container } = render(
      <ul>
        <Card item={item} onChanged={() => undefined} onDecide={onDecide} onClosed={() => undefined} />
      </ul>,
    );
    fireEvent.click(container.querySelector("[data-corner-x]")!);
    expect(onDecide).toHaveBeenCalledWith("gate-live", "deny", "inv-1");
  });

  it("closes a permission card whose park is gone when the X is clicked", async () => {
    // ⚠️ Measured 2026-12-04: the X on a dead permission card did nothing. It must
    // send the close, so the operator can always dismiss the card.
    const fetchSpy = vi.spyOn(globalThis, "fetch").mockResolvedValue(
      new Response("{}", { status: 200 }),
    );
    const { container } = renderCard(permissionItem("gate-dead", false, ""));
    fireEvent.click(container.querySelector("[data-corner-x]")!);
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        expect.stringContaining("/attention/gate-dead/close"),
        expect.anything(),
      );
    });
    fetchSpy.mockRestore();
  });
});

describe("Card undeliverable reason", () => {
  // SC5's three terminal-failure shapes, as their row data reaches the board.
  // Each reason is the delivery arm's own text, not a placeholder: the marker
  // alone tells the operator their answer was lost, and only the reason tells
  // them why.
  //
  // ⚠️ The assertion is scoped to the marker inside this card's `li.item`, never
  // to the document. A document-wide text match would pass on the reason
  // rendered anywhere — an info panel, a toast — and the criterion is that the
  // operator reads it beside the card whose answer failed.
  const terminalReasons = [
    "no wrapper-keyable session id for session e2e",
    "wrapper refused the answer (unsupported)",
    "wrapper has no record (session gone) for session e2e",
  ];

  for (const [index, reason] of terminalReasons.entries()) {
    it(`renders the arm's own reason inside the card's row (terminal case ${index + 1})`, () => {
      const itemID = `undeliverable-${index + 1}`;
      const item = boardItem(itemID, false);
      item.board = { ...item.board!, undeliverable: true, delivery_reason: reason };

      const { container } = renderCard(item);

      const row = container.querySelector(`li.item[data-item-id="${itemID}"]`);
      expect(row).not.toBeNull();
      const marker = row!.querySelector(".delivery-undeliverable");
      expect(marker).not.toBeNull();
      expect(marker!.textContent).toContain("undeliverable");
      expect(marker!.textContent).toContain(reason);
    });
  }

  // The negative half: a card whose delivery did not fail renders no marker at
  // all, so the cases above cannot pass on a marker every card draws.
  it("renders no reason line for a card whose answer was delivered", () => {
    const { container } = renderCard(boardItem("delivered", false));
    expect(container.querySelector(".delivery-undeliverable")).toBeNull();
  });

  // A reopened card carries the earlier failure on `failed_reason`; the marker
  // prefers it over the current attempt's `delivery_reason`, so the operator
  // sees why the card came back rather than why the latest attempt failed.
  it("prefers the reopened card's failed_reason over the current delivery_reason", () => {
    const item = boardItem("reopened", false);
    item.board = {
      ...item.board!,
      undeliverable: true,
      failed_reason: "answer not delivered: session ended its turn",
      delivery_reason: "retrying",
    };

    const { container } = renderCard(item);

    const marker = container.querySelector(".delivery-undeliverable");
    expect(marker).not.toBeNull();
    expect(marker!.textContent).toContain("session ended its turn");
  });
});

// A manager park card reports a prompt parked in another session's pane; the
// store refuses an arm-named close on it (PARK_CARD_CLOSE_WHILE_PARKED), so the
// board must not offer the controls that would send one. It DOES carry the
// corner X, whose act is HIDE — a card with no control at all read as broken
// (operator report, 2026-12-10).
describe("Card manager park card", () => {
  function parkItem(itemID: string, producerKind: string, dedupKey: string): BoardItem {
    const base = boardItem(itemID, false);
    return {
      ...base,
      producer_kind: producerKind,
      dedup_key: dedupKey,
      answer_mechanism: "ack",
      payload: "Question: Which fix ships first?\n1. Hook\n2. Card text",
    } as BoardItem;
  }

  it("hides, and never closes, from both controls of an open cron park card", async () => {
    const fetchSpy = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response("{}", { status: 200 }));
    const { container } = renderCard(parkItem("park-open", "cron", "park:4046cac2"));
    // The store refuses a close here, so Acknowledge must send the hide.
    fireEvent.click(container.querySelector("[data-ack]")!);
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        expect.stringContaining("/attention/park-open/hide"),
        expect.anything(),
      );
    });
    expect(fetchSpy.mock.calls.some(([url]) => String(url).endsWith("/close"))).toBe(false);
    fetchSpy.mockRestore();
    // The control itself must be present — its absence is the reported bug.
    const corner = container.querySelector("[data-corner-x]");
    expect(corner).not.toBeNull();
    // And its act must be the hide, never the close: a close here would both
    // remove the card and silence the gate.
    expect(corner?.getAttribute("data-corner-act")).toBe("hide");
  });

  it("renders answer controls on a question park card and keeps the X a HIDE", () => {
    const item = {
      ...parkItem("park-question", "cron", "park:4046cac2"),
      answer_mechanism: "message",
      ask_tool: "AskUserQuestion",
      options: [{ label: "Hook" }, { label: "Card text" }],
    } as BoardItem;
    const { container } = renderCard(item);
    // The answer form is the control the operator is meant to use — this is the
    // whole point of the question park card.
    expect(container.querySelector("form.answer")).not.toBeNull();
    expect(container.querySelector("[data-option='Hook']")).not.toBeNull();
    expect(container.querySelector("[data-option='Card text']")).not.toBeNull();
    // Still no Acknowledge: this card is answered, not acknowledged.
    expect(container.querySelector("[data-ack]")).toBeNull();
    // And the corner still HIDES. A close would write the park: row that
    // managerAnswerSuppresses reads as "answered", silencing a live gate.
    const corner = container.querySelector("[data-corner-x]");
    expect(corner?.getAttribute("data-corner-act")).toBe("hide");
  });

  it("renders the question once and the option labels only as controls", () => {
    const item = {
      ...parkItem("park-question-labels", "cron", "park:4046cac2"),
      answer_mechanism: "message",
      ask_tool: "AskUserQuestion",
      payload: "Question: Which fix ships first?",
      options: [{ label: "Hook (Recommended)" }, { label: "Card text" }],
    } as BoardItem;
    const { container } = renderCard(item);
    // The producer emits the numbered labels into the payload only when the
    // card carries no controls (see managerAskContent). On this single-question
    // card the controls below are the one rendering of them, so the question
    // line must not repeat them as inert `1. … 2. …` text.
    const question = container.querySelector(".question");
    expect(question?.textContent).toContain("Which fix ships first?");
    expect(question?.textContent).not.toContain("1. Hook (Recommended)");
    expect(question?.textContent).not.toContain("2. Card text");
    // And every label is still offered, exactly once, as an answer control.
    expect(container.querySelectorAll("[data-option='Hook (Recommended)']")).toHaveLength(1);
    expect(container.querySelectorAll("[data-option='Card text']")).toHaveLength(1);
  });

  it("keeps Acknowledge on an ordinary ack card, whose X is not a hide", () => {
    const { container } = renderCard(parkItem("ack-other", "cron", "mcp-version-gap:x"));
    expect(container.querySelector("[data-ack]")).not.toBeNull();
    const corner = container.querySelector("[data-corner-x]");
    expect(corner).not.toBeNull();
    expect(corner?.getAttribute("data-corner-act")).toBeNull();
  });
});

// The local answer lock: the card must stop offering its answer controls the
// moment the answer POST is recorded, without waiting for the board re-read
// (which can take seconds on a slow board).
function messageCard(itemID: string): BoardItem {
  const base = { item_id: itemID } as BoardItem;
  return {
    ...base,
    producer_id: "e2e",
    producer_kind: "session",
    payload: "run the command?",
    state: "open",
    answer_mechanism: "message",
    options: [{ label: "run it" }],
    created_at: "2026-12-23T10:00:00Z",
    board: { ...boardViewOf(base), speak_enabled: false },
  } as BoardItem;
}

describe("Card answer lock on the POST result", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("locks as answered as soon as the answer POST succeeds, without waiting for a board re-read", async () => {
    let resolveAnswer: (r: Response) => void = () => undefined;
    const calls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        calls.push(String(url));
        return new Promise<Response>((resolve) => {
          resolveAnswer = resolve;
        });
      }),
    );
    const { container } = renderCard(messageCard("lock-ok"));
    fireEvent.click(container.querySelector('[data-option="run it"]')!);
    fireEvent.click(container.querySelector('button[value="send"]')!);

    // Before the POST settles the card is still answerable.
    expect(container.querySelector("form.answer")).not.toBeNull();
    expect(container.querySelector("li.item")?.getAttribute("data-answered-locally")).toBeNull();

    resolveAnswer(new Response("{}", { status: 200 }));
    await waitFor(() =>
      expect(container.querySelector("li.item")?.getAttribute("data-answered-locally")).toBe("true"),
    );
    // Locked: the answer is shown as the record and no answer control remains,
    // so a second click cannot issue a second POST.
    expect(container.querySelector("form.answer")).toBeNull();
    expect(container.querySelector('button[value="send"]')).toBeNull();
    expect(container.querySelector(".record-answer")?.textContent).toContain("run it");
    expect(calls.filter((u) => u.endsWith("/answer"))).toHaveLength(1);
  });

  it("locks as answered when the store answers ALREADY_ANSWERED", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        new Response(JSON.stringify({ error: { code: "ALREADY_ANSWERED" } }), { status: 409 }),
      ),
    );
    const { container } = renderCard(messageCard("lock-already"));
    fireEvent.click(container.querySelector('[data-option="run it"]')!);
    fireEvent.click(container.querySelector('button[value="send"]')!);

    await waitFor(() =>
      expect(container.querySelector("li.item")?.getAttribute("data-answered-locally")).toBe("true"),
    );
    expect(container.querySelector("form.answer")).toBeNull();
    expect(container.querySelector(".record-answer")?.textContent).toContain("already answered");
  });

  it("keeps the card answerable when the POST is refused for another reason", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response("boom", { status: 500 })),
    );
    const { container } = renderCard(messageCard("lock-refused"));
    fireEvent.click(container.querySelector('[data-option="run it"]')!);
    fireEvent.click(container.querySelector('button[value="send"]')!);

    await waitFor(() =>
      expect(container.querySelector(".note.failed")?.textContent).toContain("500"),
    );
    expect(container.querySelector("form.answer")).not.toBeNull();
    expect(container.querySelector("li.item")?.getAttribute("data-answered-locally")).toBeNull();
  });
});

// SC2: a card served from the session record renders only the controls its
// `question.channel` can execute. Each case asserts the card's own subtree is
// present and non-empty first, so an empty render cannot pass the absence check.
function recordCardItem(
  itemID: string,
  kind: string,
  channel: string,
  activity: string,
  canRelease: boolean,
  backed = true,
): BoardItem {
  const base = { item_id: itemID } as BoardItem;
  return {
    ...base,
    producer_id: "e2e",
    producer_kind: "session",
    payload: "Which surface?",
    state: "open",
    answer_mechanism: kind === "permission" ? "permission" : "message",
    created_at: "2026-11-28T10:00:00Z",
    board: {
      ...boardViewOf(base),
      can_release: canRelease,
      question_channel: channel,
      question_kind: kind,
      question_backed: backed,
      activity,
      speak_enabled: true,
      jump_url: "/jump/" + itemID,
      jump_command: "/supervisor:jump 693",
    },
  } as BoardItem;
}

describe("Card controls follow question.channel", () => {
  const cases: {
    name: string;
    kind: string;
    channel: string;
    allowDeny: boolean;
    answerForm: boolean;
    paneNotice: boolean;
  }[] = [
    {
      name: "permission-tool permission renders Allow and Deny",
      kind: "permission",
      channel: "permission-tool",
      allowDeny: true,
      answerForm: false,
      paneNotice: false,
    },
    {
      name: "hook-permission permission renders Allow and Deny",
      kind: "permission",
      channel: "hook-permission",
      allowDeny: true,
      answerForm: false,
      paneNotice: false,
    },
    {
      name: "pane permission renders the jump link and pane notice alone",
      kind: "permission",
      channel: "pane",
      allowDeny: false,
      answerForm: false,
      paneNotice: true,
    },
    {
      name: "pane choice renders the answer form",
      kind: "choice",
      channel: "pane",
      allowDeny: false,
      answerForm: true,
      paneNotice: false,
    },
    {
      name: "pane closer renders the answer form",
      kind: "closer",
      channel: "pane",
      allowDeny: false,
      answerForm: true,
      paneNotice: false,
    },
    {
      name: "none permission renders no answer control",
      kind: "permission",
      channel: "none",
      allowDeny: false,
      answerForm: false,
      paneNotice: false,
    },
    {
      name: "none choice renders no answer control",
      kind: "choice",
      channel: "none",
      allowDeny: false,
      answerForm: false,
      paneNotice: false,
    },
    {
      name: "ask-hook renders as none until a writer exists",
      kind: "choice",
      channel: "ask-hook",
      allowDeny: false,
      answerForm: false,
      paneNotice: false,
    },
    {
      name: "stdin renders as none until a writer exists",
      kind: "permission",
      channel: "stdin",
      allowDeny: false,
      answerForm: false,
      paneNotice: false,
    },
  ];

  for (const c of cases) {
    it(c.name, () => {
      // The none fixture sets can_release: true so a card that ignored
      // question.channel would render Allow and Deny and fail here.
      const { container } = renderCard(recordCardItem("rec-" + c.kind + "-" + c.channel, c.kind, c.channel, "busy", true));
      const row = container.querySelector("li.item");
      expect(row).not.toBeNull();
      expect((row?.textContent ?? "").trim().length).toBeGreaterThan(0);
      expect(row?.querySelector("button[data-decision]") !== null).toBe(c.allowDeny);
      expect(row?.querySelector("form.answer") !== null).toBe(c.answerForm);
      expect(row?.querySelector("[data-pane-answer]") !== null).toBe(c.paneNotice);
      expect(row?.querySelector(".jump")?.textContent).toContain("/supervisor:jump 693");
    });
  }
});

describe("Card activity from the session record", () => {
  it("renders unknown for a stale record", () => {
    const { container } = renderCard(recordCardItem("stale", "permission", "none", "unknown", false));
    const row = container.querySelector("li.item");
    expect(row).not.toBeNull();
    expect(row?.querySelector("[data-activity]")?.textContent).toBe("unknown");
  });

  it("renders the record's activity inside the freshness window", () => {
    const { container } = renderCard(recordCardItem("fresh", "permission", "none", "busy", false));
    const row = container.querySelector("li.item");
    expect(row).not.toBeNull();
    expect(row?.querySelector("[data-activity]")?.textContent).toBe("busy");
  });
});

describe("Card record card corner and backing", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  // The operator's rule (2026-12-26): every card has an X, and every open card
  // has an answer form, Allow/Deny or Acknowledge.
  for (const kind of ["permission", "choice", "closer"]) {
    for (const channel of ["permission-tool", "hook-permission", "pane", "none"]) {
      for (const activity of ["busy", "idle", "unknown"]) {
        for (const backed of [true, false]) {
          const id = `rec-${kind}-${channel}-${activity}-${backed ? "backed" : "unbacked"}`;
          it(`gives ${id} an X and exactly one way to settle it`, () => {
            const { container } = renderCard(recordCardItem(id, kind, channel, activity, backed, backed));
            const row = container.querySelector("li.item");
            expect(row).not.toBeNull();
            expect(row?.querySelector("[data-corner-x]")).not.toBeNull();
            const controls = ["form.answer", "button[data-decision='allow']", "[data-ack]"].filter(
              (selector) => row?.querySelector(selector),
            );
            expect(controls).toHaveLength(1);
          });
        }
      }
    }
  }

  it("hides from the X and from Acknowledge on a live record card", async () => {
    const fetchSpy = vi
      .spyOn(globalThis, "fetch")
      .mockImplementation(async () => new Response("{}", { status: 200 }));
    const { container } = renderCard(recordCardItem("rec-live", "permission", "pane", "busy", false));
    fireEvent.click(container.querySelector("[data-corner-x]")!);
    fireEvent.click(container.querySelector("[data-ack]")!);
    await waitFor(() => expect(fetchSpy).toHaveBeenCalledTimes(2));
    for (const [url] of fetchSpy.mock.calls) {
      expect(String(url)).toContain("/attention/rec-live/hide");
    }
    fetchSpy.mockRestore();
  });

  it("closes an answered record card when the store refuses the hide", async () => {
    const fetchSpy = vi
      .spyOn(globalThis, "fetch")
      .mockImplementation(async (url) =>
        String(url).endsWith("/hide") ? new Response("{}", { status: 409 }) : new Response("{}", { status: 200 }),
      );
    const item = { ...recordCardItem("rec-answered", "closer", "pane", "idle", false), answered_at: "2026-11-28T10:01:00Z" };
    const { container } = renderCard(item as BoardItem);
    fireEvent.click(container.querySelector("[data-corner-x]")!);
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        expect.stringContaining("/attention/rec-answered/close"),
        expect.anything(),
      );
    });
    fetchSpy.mockRestore();
  });

  it("offers a HIDE corner on a stale record card with no answer control", async () => {
    const fetchSpy = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response("{}", { status: 200 }));
    const { container } = renderCard(
      recordCardItem("rec-stale-hide", "permission", "pane", "unknown", false),
    );
    const row = container.querySelector("li.item");
    expect(row).not.toBeNull();
    const corner = row?.querySelector("[data-corner-x]");
    expect(corner).not.toBeNull();
    expect(corner?.getAttribute("data-corner-act")).toBe("hide");
    fireEvent.click(corner!);
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith(
        expect.stringContaining("/attention/rec-stale-hide/hide"),
        expect.anything(),
      );
    });
    fetchSpy.mockRestore();
  });

  it("offers no verdict on an unbacked permission card", () => {
    const { container } = renderCard(
      recordCardItem("rec-unbacked", "permission", "permission-tool", "busy", true, false),
    );
    const row = container.querySelector("li.item");
    expect(row).not.toBeNull();
    expect(row?.querySelector("button[data-decision]")).toBeNull();
    expect(row?.querySelector("[data-ack]")).not.toBeNull();
  });

  it("omits store-scoped controls on a record card with no backing store item", () => {
    const { container } = renderCard(
      recordCardItem("rec-unbacked-controls", "permission", "none", "busy", true, false),
    );
    const row = container.querySelector("li.item");
    expect(row).not.toBeNull();
    expect(row?.querySelector("[data-speak]")).toBeNull();
    expect(row?.querySelector("[data-flag-control]")).toBeNull();
    expect(row?.querySelector("[data-rate-control]")).toBeNull();
  });

  it("keeps store-scoped controls on a record card backed by a store item", () => {
    const { container } = renderCard(
      recordCardItem("rec-backed-controls", "permission", "none", "busy", true, true),
    );
    const row = container.querySelector("li.item");
    expect(row).not.toBeNull();
    expect(row?.querySelector("[data-speak]")).not.toBeNull();
    expect(row?.querySelector("[data-flag-control]")).not.toBeNull();
    expect(row?.querySelector("[data-rate-control]")).not.toBeNull();
  });
});

describe("Card record permission deliverability", () => {
  it("offers no Allow/Deny when the server reports the permission card is not deliverable", () => {
    const { container } = renderCard(
      recordCardItem("rec-held", "permission", "permission-tool", "busy", false),
    );
    const row = container.querySelector("li.item");
    expect(row).not.toBeNull();
    expect((row?.textContent ?? "").trim().length).toBeGreaterThan(0);
    expect(row?.querySelector("button[data-decision]")).toBeNull();
  });

  it("shows the hold reason on a held record permission card off the pane channel", () => {
    const item = recordCardItem("rec-held-reason", "permission", "permission-tool", "busy", false);
    item.board = {
      ...(item.board as NonNullable<BoardItem["board"]>),
      gate_hold_reason: "queued behind another prompt of this session",
    };
    const { container } = renderCard(item);
    const row = container.querySelector("li.item");
    expect(row).not.toBeNull();
    expect(row?.querySelector("button[data-decision]")).toBeNull();
    const notice = row?.querySelector("[data-pane-answer]");
    expect(notice).not.toBeNull();
    expect(notice?.textContent).toContain("queued behind another prompt of this session");
  });

  it("shows the hold reason on a held record permission card with channel none", () => {
    const item = recordCardItem("rec-held-none", "permission", "none", "busy", false);
    const { container } = renderCard(item);
    const row = container.querySelector("li.item");
    expect(row).not.toBeNull();
    expect(row?.querySelector("button[data-decision]")).toBeNull();
    expect(row?.querySelector("[data-pane-answer]")).not.toBeNull();
  });
});
