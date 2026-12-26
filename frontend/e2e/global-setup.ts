// Builds and starts the real binary, hermetically, for the whole Playwright run.
//
// It mirrors the Go e2e suite's setup (e2e/board_test.go BeforeSuite): a temp
// datadir, a temp session registry holding the fixture sessions, the legacy
// jump listener and the bearer-token listener disabled, and one spawn-ledger
// row per fixture session posted through the running binary's own endpoint.
//
// Everything the binary would otherwise read from the host is pointed at the
// temp root — the vault, the unforwarded-closers state, the statusline context
// dir, the session heartbeat store and the wrapper URL — so a run cannot touch
// real state. The read-aloud route is disabled server-side (`-tts-url ""`); the
// specs that exercise it intercept the request in the browser.

import { execFileSync, spawn, spawnSync } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import net from "node:net";
import os from "node:os";
import path from "node:path";

import { FLEET_SESSION_ID, SESSION_ID, SPAWNER_TOKEN, STATE_PATH, TAB_SESSION_ID } from "./support";

// REAPER_SOURCE runs as its own detached process (node -e) and kills the
// spawned binary once the runner's pid disappears. macOS has no parent-death
// signal, so a killed runner (Ctrl-C, SIGKILL, a harness timeout) would
// otherwise leave the detached binary and its temp root behind: teardown only
// runs on the clean path. The supervisor polls every 500 ms and removes the
// binary, its temp root and the state file, which is exactly what teardown
// would have done.
const REAPER_SOURCE = `
const parentPid = Number(process.argv[1]);
const childPid = Number(process.argv[2]);
const root = process.argv[3];
const statePath = process.argv[4];
const fs = require("node:fs");
const { execFileSync } = require("node:child_process");
const alive = (pid) => {
  try {
    process.kill(pid, 0);
    return true;
  } catch (err) {
    return err.code === "EPERM";
  }
};
// Identity, not just liveness: the child may already have exited (a clean run's
// teardown kills it) and its pid may have been reused before the next tick.
// Only kill a pid whose command still names this run's own temp root.
const ownsChild = () => {
  try {
    return execFileSync("ps", ["-o", "command=", "-p", String(childPid)], {
      encoding: "utf8",
    }).includes(root);
  } catch {
    return false;
  }
};
// The state file is a single shared slot: a concurrent run may have overwritten
// it after this one started. Delete it only while it still describes this run's
// child, or a killed run's supervisor erases the live sibling's state and
// orphans that sibling's binary.
const ownsState = () => {
  try {
    return JSON.parse(fs.readFileSync(statePath, "utf8")).pid === childPid;
  } catch {
    return false;
  }
};
const timer = setInterval(() => {
  if (alive(parentPid)) return;
  clearInterval(timer);
  if (ownsChild()) {
    try {
      process.kill(childPid, "SIGKILL");
    } catch {
      /* already gone */
    }
  }
  try {
    fs.rmSync(root, { recursive: true, force: true });
  } catch {
    /* best effort */
  }
  if (ownsState()) {
    try {
      fs.rmSync(statePath, { force: true });
    } catch {
      /* best effort */
    }
  }
  process.exit(0);
}, 500);
`;

function isAlive(pid: number): boolean {
  try {
    process.kill(pid, 0);
    return true;
  } catch (err) {
    return (err as NodeJS.ErrnoException).code === "EPERM";
  }
}

// A temp root this function is willing to remove: a direct child of the OS temp
// dir carrying the prefix global-setup's own mkdtemp uses. The path comes from a
// JSON file, so an unvalidated rm -rf could be pointed anywhere.
function isSafeRoot(root: string): boolean {
  return (
    path.dirname(path.resolve(root)) === path.resolve(os.tmpdir()) &&
    path.basename(root).startsWith("attention-react-e2e-")
  );
}

// Identity, not just liveness: the recorded pid may have been reused since the
// state file was written, so only signal a pid whose command names that root.
function ownsRoot(pid: number, root: string): boolean {
  try {
    const out = execFileSync("ps", ["-o", "command=", "-p", String(pid)], {
      encoding: "utf8",
    });
    return out.includes(root);
  } catch {
    return false;
  }
}

// reapStaleRun kills a previous run's binary only when that run's *runner* is
// provably dead. STATE_PATH is a single slot and concurrent e2e runs exist, so
// provenance has to come from the recorded runner pid — a path glob would kill
// a live sibling run. A state file without a runnerPid (written by an older
// build) is left alone for the same reason.
function reapStaleRun(): void {
  if (!fs.existsSync(STATE_PATH)) return;
  let prev: { pid?: number; root?: string; runnerPid?: number };
  try {
    prev = JSON.parse(fs.readFileSync(STATE_PATH, "utf8")) as typeof prev;
  } catch {
    return;
  }
  if (typeof prev.pid !== "number" || typeof prev.runnerPid !== "number") return;
  if (isAlive(prev.runnerPid)) return;
  if (prev.root && isSafeRoot(prev.root)) {
    if (ownsRoot(prev.pid, prev.root)) {
      try {
        process.kill(prev.pid, "SIGKILL");
      } catch {
        /* already gone */
      }
    }
    try {
      fs.rmSync(prev.root, { recursive: true, force: true });
    } catch {
      /* best effort */
    }
  }
  // Re-read before removing the shared slot: a concurrent run may have claimed it
  // since the read above.
  try {
    const cur = JSON.parse(fs.readFileSync(STATE_PATH, "utf8")) as { pid?: number };
    if (cur.pid === prev.pid) fs.rmSync(STATE_PATH, { force: true });
  } catch {
    /* gone or unreadable */
  }
}

function frontendDir(): string {
  const cwd = process.cwd();
  if (fs.existsSync(path.join(cwd, "playwright.config.ts"))) return cwd;
  if (fs.existsSync(path.join(cwd, "frontend", "playwright.config.ts"))) {
    return path.join(cwd, "frontend");
  }
  throw new Error(`cannot locate frontend/ from cwd ${cwd}`);
}

function freePort(): Promise<number> {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.once("error", reject);
    srv.listen(0, "127.0.0.1", () => {
      const addr = srv.address();
      const port = typeof addr === "object" && addr ? addr.port : 0;
      srv.close(() => resolve(port));
    });
  });
}

async function waitHealthy(baseURL: string, deadlineMs = 40000): Promise<void> {
  const deadline = Date.now() + deadlineMs;
  let lastError = "no attempt";
  while (Date.now() < deadline) {
    try {
      const res = await fetch(`${baseURL}/healthz`);
      if (res.ok) return;
      lastError = `status ${res.status}`;
    } catch (err) {
      lastError = String(err);
    }
    await new Promise((r) => setTimeout(r, 150));
  }
  throw new Error(`binary did not become healthy at ${baseURL}: ${lastError}`);
}

// waitReady polls /readiness until the binary has finished its init steps.
// /healthz answers 200 while the store is still opening, and every API route
// answers 503 {"status":"starting"} until then — seeding the ledger right after
// /healthz raced that window.
async function waitReady(baseURL: string, deadlineMs = 40000): Promise<void> {
  const deadline = Date.now() + deadlineMs;
  let lastError = "no attempt";
  while (Date.now() < deadline) {
    try {
      const res = await fetch(`${baseURL}/readiness`);
      if (res.ok) return;
      lastError = `status ${res.status}`;
    } catch (err) {
      lastError = String(err);
    }
    await new Promise((r) => setTimeout(r, 100));
  }
  throw new Error(`binary did not become ready at ${baseURL}: ${lastError}`);
}

// startTTSStub stands in for the tts server, mirroring the Go suite's ttsStub
// (e2e/board_test.go): the board proxies its read-aloud control to POST /say
// and the stub answers with a message id. It lives in the runner process for
// the whole run; unref() keeps it from holding the process open.
function startTTSStub(): Promise<string> {
  const server = http.createServer((req, res) => {
    if (req.url !== "/say") {
      res.statusCode = 404;
      res.end();
      return;
    }
    req.resume();
    req.on("end", () => {
      res.setHeader("Content-Type", "application/json");
      res.end(JSON.stringify({ message_id: "stub-message-1" }));
    });
  });
  return new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, "127.0.0.1", () => {
      server.unref();
      const addr = server.address();
      const port = typeof addr === "object" && addr ? addr.port : 0;
      resolve(`http://127.0.0.1:${port}`);
    });
  });
}

// startWrapperStub stands in for claude-wrapper, mirroring the Go suite's
// wrapperStub (e2e/board_test.go): the same three routes the delivery arm calls
// — Probe (GET sessions/<id>), AnswerViaWrapper (POST .../answer) and
// DeliverMessage (POST .../message).
//
// ⚠️ It is what makes an answer SETTLE. `answered` means DELIVERED
// (attention-store-impl.go § the HOLD), so an answered card stays `open` +
// answered_at — a HELD card the board renders by design — until the watcher's
// delivery arm observes a delivery and SettleAnswer moves it. Without an arm to
// deliver to, every answered card stays held forever and no spec that waits for
// the card to leave the board can pass. The arm is registered by
// `-probe-delivery-url`; this stub is the external half it delivers through.
function startWrapperStub(): Promise<string> {
  const pending = new Map<string, number>();
  const server = http.createServer((req, res) => {
    const parts = (req.url ?? "").split("/").filter((p) => p.length > 0);
    if (parts.length < 4 || parts[0] !== "api" || parts[2] !== "sessions") {
      res.statusCode = 404;
      res.end();
      return;
    }
    const sessionId = parts[3];
    req.resume();
    req.on("end", () => {
      if (req.method === "GET" && parts.length === 4) {
        const n = pending.get(sessionId) ?? 1;
        pending.set(sessionId, n);
        res.setHeader("Content-Type", "application/json");
        res.end(
          JSON.stringify({
            state: "running",
            mode: "headless",
            question: { request_id: `req-${sessionId}-${n}` },
          }),
        );
        return;
      }
      if (
        req.method === "POST" &&
        parts.length === 5 &&
        (parts[4] === "answer" || parts[4] === "message")
      ) {
        pending.set(sessionId, (pending.get(sessionId) ?? 0) + 1);
        res.setHeader("Content-Type", "application/json");
        res.end(JSON.stringify({}));
        return;
      }
      res.statusCode = 404;
      res.end();
    });
  });
  return new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, "127.0.0.1", () => {
      server.unref();
      const addr = server.address();
      const port = typeof addr === "object" && addr ? addr.port : 0;
      resolve(`http://127.0.0.1:${port}`);
    });
  });
}

function writeSessionRegistry(dir: string): void {
  fs.mkdirSync(dir, { recursive: true });
  // `nameSource: user` is load-bearing: only that source renders a session
  // name, and the name is what a navigation line would show.
  //
  // The live "Fleet Manager" entry is load-bearing too: a live Fleet Manager
  // covers every session with no live ancestor (pkg/worker-coverage.go), so the
  // e2e and e2e-tab cards are COVERED — hidden on the managers-only view — while
  // the Fleet Manager's own card has no relaying parent and is UNCOVERED.
  for (const [file, sessionId, name] of [
    ["e2e.json", SESSION_ID, "e2e"],
    ["e2e-tab.json", TAB_SESSION_ID, "e2e-tab"],
    ["e2e-fleet.json", FLEET_SESSION_ID, "Fleet Manager"],
  ] as const) {
    fs.writeFileSync(
      path.join(dir, file),
      JSON.stringify({ sessionId, name, nameSource: "user" }),
    );
  }
}

async function seedLedger(
  baseURL: string,
  sessionId: string,
  mode: string,
  cwd: string,
): Promise<void> {
  const res = await fetch(`${baseURL}/api/1.0/session-ledger`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      session_id: sessionId,
      mode,
      // The headless arm resumes in the ledger row's cwd and refuses a row that
      // carries none, so the fixture row names the run's own temp root.
      cwd,
      location: "local",
      spawned_at: new Date().toISOString(),
    }),
  });
  if (!res.ok) {
    throw new Error(`seed session ledger returned ${res.status}: ${await res.text()}`);
  }
}

export default async function globalSetup(): Promise<void> {
  reapStaleRun();
  const frontend = frontendDir();
  const repoRoot = path.resolve(frontend, "..");

  // The binary embeds frontend/dist. Build it once when it is missing rather
  // than serving an empty #root.
  if (!fs.existsSync(path.join(frontend, "dist", "index.html"))) {
    const built = spawnSync("npm", ["run", "build"], { cwd: frontend, stdio: "inherit" });
    if (built.status !== 0) {
      throw new Error("frontend build failed; run `npm --prefix frontend run build`");
    }
  }

  const root = fs.mkdtempSync(path.join(os.tmpdir(), "attention-react-e2e-"));
  const bin = path.join(root, "attention-controller");
  const build = spawnSync("go", ["build", "-o", bin, "."], {
    cwd: repoRoot,
    stdio: "inherit",
  });
  if (build.status !== 0) {
    throw new Error("go build failed for the e2e binary");
  }

  const sessionsDir = path.join(root, "sessions");
  writeSessionRegistry(sessionsDir);

  const ttsURL = await startTTSStub();
  const wrapperURL = await startWrapperStub();
  const port = await freePort();
  const baseURL = `http://127.0.0.1:${port}`;
  const logPath = path.join(root, "server.log");
  const log = fs.openSync(logPath, "w");

  const proc = spawn(
    bin,
    [
      "-listen", `127.0.0.1:${port}`,
      "-datadir", path.join(root, "data"),
      "-sessions-dir", sessionsDir,
      "-attention-state-dir", path.join(root, "state"),
      "-unforwarded-state-dir", path.join(root, "unforwarded"),
      "-attention-context-dir", path.join(root, "context"),
      "-session-heartbeat-dir", path.join(root, "heartbeat"),
      // The sweep-gate notify job resolves its state root from the home dir by
      // default, which would point this run at the DEPLOYED board's own store
      // in the service's Application Support tree. Left unset, this harness
      // writes ledger rows, snapshots and digests interleaved with the running
      // board's own — a test row a real classifier reads as real.
      "-sweep-gate-state-dir", path.join(root, "sweep-gate"),
      "-vault-dir", "",
      // Empty disables the legacy pane-addressed jump listener (default is a
      // real address this suite must not bind) and the bearer-token listener.
      "-jump-listen", "",
      "-attention-store-listen", "",
      // ⚠️ `-probe-mode` + `-probe-delivery-url` register the REAL
      // answer-delivery arm against the stub wrapper — the product's own
      // watcher + headless delivery, not a settle shim — which is what lets an
      // answered card reach `answered` and leave the board. Without it every
      // held card stays open forever (probe_mode_wiring.go), and the specs that
      // assert the card leaves the board can never pass.
      //
      // ⚠️ It also skips the arms that read outside the datadir (event-ingest,
      // manager-wake, context-crossing, …), which is what keeps this run
      // hermetic: unpinned, the suite's watcher probed and delivered through the
      // LIVE claude-wrapper on 127.0.0.1:18090 and its stub never saw the
      // request. The Go suite pins the same two URLs for the same reason.
      "-probe-mode",
      "-probe-delivery-url", wrapperURL,
      "-attention-wrapper-url", wrapperURL,
      // The stub tts server, so the board renders its read-aloud control as
      // it does in production; the speak specs still intercept the request
      // in the browser to assert its shape.
      "-tts-url", ttsURL,
      "-v", "0",
    ],
    {
      cwd: repoRoot,
      detached: true,
      stdio: ["ignore", log, log],
      // Lets a spec bind a child token and post a session record.
      env: { ...process.env, ATTENTION_SPAWNER_TOKEN: SPAWNER_TOKEN },
    },
  );
  proc.unref();
  fs.closeSync(log);

  if (!proc.pid) throw new Error("binary did not start");
  fs.writeFileSync(
    STATE_PATH,
    JSON.stringify(
      { baseURL, root, pid: proc.pid, bin, logPath, runnerPid: process.pid },
      null,
      2,
    ),
  );

  // Watch the runner from a detached supervisor, so a killed run still reaps the
  // binary and its temp root (see REAPER_SOURCE).
  const reaper = spawn(
    process.execPath,
    ["-e", REAPER_SOURCE, String(process.pid), String(proc.pid), root, STATE_PATH],
    { detached: true, stdio: "ignore" },
  );
  reaper.unref();

  try {
    await waitHealthy(baseURL);
    await waitReady(baseURL);
    await seedLedger(baseURL, SESSION_ID, "headless", root);
    await seedLedger(baseURL, TAB_SESSION_ID, "interactive", root);
  } catch (err) {
    try {
      process.kill(-proc.pid, "SIGKILL");
    } catch {
      /* already gone */
    }
    throw err;
  }
}
