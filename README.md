# attention-controller

[![Go Reference](https://pkg.go.dev/badge/github.com/bborbe/attention-controller.svg)](https://pkg.go.dev/github.com/bborbe/attention-controller)
[![CI](https://github.com/bborbe/attention-controller/actions/workflows/ci.yml/badge.svg)](https://github.com/bborbe/attention-controller/actions/workflows/ci.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/bborbe/attention-controller)](https://goreportcard.com/report/github.com/bborbe/attention-controller)

**A template/attention-controller project for creating new Go microservices.** This project demonstrates patterns and integration of common technologies, serving as a copy-paste starting point for new services rather than a complete production implementation.

---

## Table of Contents

* [Requirements](#requirements)
* [Technologies Demonstrated](#technologies-demonstrated)
* [Installation](#installation)
* [Quick Start](#quick-start)
* [Standard Endpoints](#standard-endpoints)
* [Development Commands](#development-commands)
* [Configuration](#configuration)
* [Deployment](#deployment)
  * [Kubernetes](#kubernetes)
  * [Docker](#docker)
* [State Folder Ownership](#state-folder-ownership)
* [Architecture](#architecture)
* [API Documentation](#api-documentation)
* [Testing](#testing)
* [Usage as Template](#usage-as-template)
* [License](#license)

---

## Requirements

- **Go 1.27+** (tested with Go 1.27.2 or later)
- **Docker** (for containerized builds)
- **Make** (for development commands)
- **Kafka** (optional, for message broker features)

---

## Technologies Demonstrated

- **Go**: Modern Go service with proper project structure
- **Docker**: Containerization with multi-stage builds
- **Kubernetes**: Complete deployment manifests (Deployment/StatefulSet options)
- **Kafka**: Message broker integration with producers/consumers
- **BoltDB**: Local embedded database for persistent storage
- **HTTP Services**: RESTful API with standard endpoints
- **Monitoring**: Prometheus metrics and Sentry error tracking
- **Security**: Comprehensive vulnerability scanning and license management

---

## Installation

As a template project, you typically copy this repository rather than installing it as a dependency. However, if you need to reference it:

```bash
go get github.com/bborbe/attention-controller
```

## Quick Start

```bash
# Install dependencies
make deps

# Run the service locally
make run

# Run full development workflow
make precommit
```

## Standard Endpoints

| Endpoint | Description |
|----------|-------------|
| `/healthz` | Health check (200 as soon as the listener binds) |
| `/readiness` | Readiness check (503 until initialization finishes) |
| `/metrics` | Prometheus metrics |
| `/resetdb` | Database reset |
| `/setloglevel/{level}` | Dynamic log level adjustment |
| `/testloglevel` | Test logging at all levels |
| `/sentryalert` | Test Sentry integration |
| `/debug/pprof/` | Go runtime profiles — CPU (`?seconds=N`), heap, goroutine, cmdline, trace. ⚠️ Unauthenticated, and mounted **only when the listen address is loopback**: `/cmdline` publishes the process argv, which can carry `-attention-store-token`. A non-loopback bind logs and skips the registration. |

The board listener binds before initialization. Until init finishes, `GET /` renders a "starting" page naming the pending step (auto-refresh 2 s) and every other route — `/api/1.0/...` included — answers HTTP 503 `{"status":"starting","step":"<name>"}`; `/healthz` and `/metrics` answer normally. Each init step logs `init step=<name> action=start|done|failed`, and a failed step exits the process non-zero.

## Development Commands

```bash
make ensure    # Dependency management (go mod tidy, verify)
make format    # Code formatting (gofmt, goimports-reviser, golines)
make generate  # Code generation
make test      # Run tests with coverage
make check     # Security and quality checks (vet, errcheck, vulncheck, osv-scanner, trivy)
make precommit # Complete development workflow
```

## Configuration

Configuration is managed through environment variables. See `example.env` for development defaults.

### Runtime Configuration

| Variable | Description | Default |
|----------|-------------|---------|
| `KAFKA_BROKERS` | Kafka broker addresses | `localhost:9092` |
| `LISTEN` | HTTP server listen address | `:8080` |
| `SENTRY_DSN` | Sentry error tracking DSN | (required for production) |
| `SENTRY_PROXY` | Sentry proxy URL | (optional) |
| `DATADIR` | Database storage directory | (required) |
| `BATCH_SIZE` | Kafka batch consume size | `1` |

### Build/Deployment Configuration

| Variable | Description |
|----------|-------------|
| `DOCKER_REGISTRY` | Docker registry for image publishing |
| `IMAGE` | Docker image name |
| `CLUSTER_CONTEXT` | Kubernetes cluster context |
| `BUILD_GIT_VERSION` | Build version (auto-set in CI/Docker) |
| `BUILD_GIT_COMMIT` | Build commit hash (auto-set in CI/Docker) |
| `BUILD_DATE` | Build timestamp (auto-set in CI/Docker) |

## Deployment

### Local (launchd)

There is no Kubernetes deploy. The store runs on this machine as the launchd job
`com.github.bborbe.attention-controller`, serving `http://127.0.0.1:18080`:

```bash
make install          # build → codesign → retain .prev → restart → readiness gate
make launchd-reload   # restart only, same gate
make install-bin      # build + install, no restart
```

⚠️ **Never split `launchctl bootout` from `launchctl bootstrap` — reload is one command: `make launchd-reload`.**
Run `make launchd-reload` as a single command (one `attention-controller-approve-run` card when
the session is headless): it boots the job out, waits for launchd to release it, bootstraps, and
gates on `/readiness`, `/healthz` and the footer commit. The installed binary path is resolved
from the plist's `ProgramArguments[0]` — the brew-cask symlink
`/opt/homebrew/bin/attention-controller` on a cask install, `~/.local/bin/attention-controller`
on a source install — and when `ProgramArguments[0]` is a shell shim (the sign-at-launch
pattern), the gate follows the shim to its source binary (the fallback `exec` target, e.g.
`/opt/homebrew/bin/attention-controller`), not the `.signed` copy the shim execs first, so the
identity gate checks the build the next launch will serve. When no
`.prev` binary exists (a cask install has none), a failed start re-bootstraps the installed build
once before reporting the board dark.

⚠️ **`make install` refuses when the launchd job runs a different binary than the one it
writes.** `make install` builds into `$(INSTALL_BIN)` (`~/.local/bin/attention-controller`)
and then restarts the job and gates on the board serving that build. On a Mac where the job
runs the sign-at-launch shim → Homebrew cask, that path is never executed: the guard compares
the job's resolved binary against `$(INSTALL_BIN)` before building or writing anything and
exits non-zero naming both paths. Deploy a release on the Mac with
`brew update && brew upgrade --cask attention-controller`, then `make launchd-reload`;
`make install` remains the source-install path where the plist names
`~/.local/bin/attention-controller` directly.

⚠️ **`make install` is a gate, not a restart.** It is not done until the board
serves the build it installed: `cmd/deploy` polls `/readiness`, `/healthz` and the
serving page's own commit footer for 90 s and, when they do not answer, restores
`~/.local/bin/attention-controller.prev` and restarts inside a 30 s budget — so a
start plus a rollback can never exceed two minutes. Exit codes: `0` serving,
`1` rolled back and serving the previous build, `2` board dark, `3` aborted
before anything was restarted. A failed start posts one card, after the rollback
has the previous board serving.

⚠️ **Sign every deploy — never install a plain `go build` binary.** The service
reads the vault under `~/Documents` at startup, and macOS privacy control (TCC)
keys that grant to the binary's signature. A plain `go build` binary is ad-hoc
signed, so every rebuild is a new identity and startup blocks in `open()` on the
vault until access is granted again — the board and the `:1337` jump listener
stay down meanwhile (2026-10-03, ~38 min). `make install` signs with
`CODESIGN_IDENTITY` (default `bborbe local codesign`) and the fixed identifier
`de.bborbe.attention-controller`, so one Documents / Full Disk Access grant
survives rebuilds. The identity must be in the login keychain:
`security find-identity -p codesigning`.

⚠️ **Build the package (`.`), never the file list (`main.go`).** The two forms
differ in one way that matters here: `go build main.go` builds a list of files
rather than a package, and that **suppresses Go's automatic VCS stamping**. A
binary built that way carries no `vcs.revision`, so it cannot say which source it
came from — and the board's footer renders an explicit "no build identity" line
instead of the version and sha. The recipe above is what keeps the stamp.

Confirm the deployed artifact's own identity with:

```bash
go version -m ~/.local/bin/attention-controller | grep vcs.revision
```

That reads the running binary, not the checkout: it answers *which build is
deployed*, which is the question the footer exists to answer. The binary's mtime
does not — it proves a build happened, not what was built.

The plist lives at `~/Library/LaunchAgents/com.github.bborbe.attention-controller.plist`.

### Docker

Multi-stage Docker build included. See `Dockerfile` and `Makefile.docker`.

## State Folder Ownership

`~/.claude/state` is shared by several programs. The table records, per folder, which program owns it and which only read it. **The target state is one writer per folder; today only `state/command-approval` holds it.**

| Folder | Writer | Readers | Exceptions |
|---|---|---|---|
| `state/attention` | **`attention-controller`** (`pkg/attnlog/store.go`) — the store writes `<sid>.open.json` and `<sid>.events.jsonl` from the push (`pkg/attnlog/gate.go:232-234`) | `claude-supervisor` (`pkg/roundreadings/readers.go:28`) | **Three.** (1) `.events.jsonl` stays with `~/.claude/hooks/attention-log.py`: the store appends only `open` and close records, while the hook appends every event kind. (2) `.answer.json` stays with the producers (`attention-answer.py`, `worker-question-router.py`, `server/answer-marker.mjs`): `attention-log.py` reads it and nothing else records a real answerer. (3) `.posted.json` stays with `attention-ask.py`: the hook's `Stop` branch reads it to suppress a duplicate echo. |
| `state/command-approval` | **`attention-controller`** (`cmd/approve-run`) | — | None. The only folder at the target state. |
| `state/worker-manager` | **`claude-supervisor`** — from **four** paths, all load-bearing: `scripts/fleet-register.py` and the Go `NewFileFleetRegistrar` (`pkg/managerliveness/effects.go:142`) write the fleet record; `scripts/reset.py:338` writes the tier-specific record `/supervisor:reset` depends on; `scripts/fleet-reset.py:742` clears the directory on a deliberate wipe | `claude-supervisor` (`pkg/managerliveness/liveness.go`), `attention-controller` (`pkg/fleet-manager-registry.go`) | None removable. The four write **different things** on purpose — two are one fleet record in two languages, one is the reset command's own effect, one is a wipe. No deletion is safe. |

**What this means in practice.** `state/attention` reaches one writer only for `.open.json`; the three exceptions above are permanent until the hook's read path moves to the store, which is tracked separately. `state/worker-manager` does not reach one writer at all, and that is a documentation fact rather than open work: its writers each have a job. **The count is not claimed exhaustive** — a grep for the path returns a set that changes as the tree moves (it read 12 when first measured, 18 an hour later, 26 the next time), so the figures above are illustrative rather than a census.

> **Status 2026-12-11.** Measured, not aspirational: the table names what each program actually writes today. It replaced an earlier version that described a migration which turned out not to be possible — the store's record was verified complete for every field the hook reads, and the four `worker-manager` writers were each read in turn and found load-bearing.

## Architecture

Standard Go microservice architecture:

- `main.go` - Application entry point with dependency injection
- `pkg/factory/` - Factory functions for handler creation
- `pkg/handler/` - HTTP handlers for various endpoints
- `frontend/` - The attention board: a React app built by Vite into `frontend/dist`, embedded into the binary by `assets.go` (`//go:embed all:frontend/dist`) and served at `/` and `/assets/` by `pkg/handler/attention-react-page.go`, which also injects the build-identity footer. The board's population is `GET /api/1.0/attention/board` — operator-targeted open rows plus the answered records it dims, each with its server-derived `board` render data — and it re-reads that endpoint on every `GET /api/1.0/attention/stream` frame. ⚠️ `GET /api/1.0/attention` is a different set: the arms' read of every OPEN item, any target, excluding answered ones. Neither endpoint is "the board" on its own; see `docs/attention-board.md`. There is no server-rendered HTML board.
- Uses proven libraries for service framework, HTTP handling, Kafka, database, and monitoring

## API Documentation

For complete API documentation of the handlers and packages, visit [pkg.go.dev](https://pkg.go.dev/github.com/bborbe/attention-controller).

---

## Testing

Uses Ginkgo BDD framework with Gomega matchers. Run tests with `make test` or `ginkgo run ./...`.

Example tests are included to demonstrate testing patterns - copy and adapt these when building your service.

## Usage as Template

1. Copy this repository as a starting point for your new service
2. Update service name throughout (replace "attention-controller")
3. Modify handlers and add your business logic
4. Update configuration in `example.env` and K8s manifests
5. Implement your specific Kafka consumers/producers and database schema

---

## The daemon boundary

Every call between claude-supervisor and attention-controller is an HTTP route with a named direction. This table is the contract: a route added on either side must be listed here, and `interaction_table_test.go` fails when it is not.

<!-- interaction-table:start -->
| Method | Route | Direction | Purpose |
|--------|-------|-----------|---------|
| GET | /api/1.0/attention | claude-supervisor → attention-controller | List open cards |
| POST | /api/1.0/attention | claude-supervisor → attention-controller | Post a card |
| GET | /api/1.0/attention/{itemID} | claude-supervisor → attention-controller | Read one card |
| POST | /api/1.0/attention/{itemID}/answer | claude-supervisor → attention-controller | Answer a card |
| POST | /api/1.0/attention/{itemID}/attempt | claude-supervisor → attention-controller | Record a delivery attempt |
| POST | /api/1.0/attention/{itemID}/close | claude-supervisor → attention-controller | Close a card |
| POST | /api/1.0/attention/{itemID}/escalate | claude-supervisor → attention-controller | Escalate a card |
| GET | /api/1.0/attention/history | claude-supervisor → attention-controller | Read answered cards |
| POST | /api/1.0/attention-child-token | claude-supervisor → attention-controller | Mint a child token |
| GET | /api/1.0/session-ledger | claude-supervisor → attention-controller | Read spawn rows |
| POST | /api/1.0/session-ledger | claude-supervisor → attention-controller | Publish a spawn row |
| GET | /api/1.0/session-ledger/{sessionID} | claude-supervisor → attention-controller | Read one spawn row |
| PATCH | /api/1.0/session-ledger/{sessionID} | claude-supervisor → attention-controller | Amend a spawn row |
| GET | /api/1.0/session-heartbeat | claude-supervisor → attention-controller | Read live sessions |
| POST | /api/1.0/session-heartbeat | claude-supervisor → attention-controller | Publish a heartbeat |
| POST | /api/1.0/session-record/{sessionID}/observed | claude-supervisor → attention-controller | Publish a session's observed record. The writer is claude-wrapper for a headless session (a separate repo boundary, not listed here) and the tab's own hook writer — claude-supervisor's — for a tab. Refused with 403 for any caller that does not hold the token minted for the session id in the path. |
| GET | /api/1.0/who-needs-me | claude-supervisor → attention-controller | Read the needs-you feed |
| POST | /api/1.0/pending-wakes/drain | claude-supervisor → attention-controller | Drain queued wakes |
| GET | /api/1.0/sessions | attention-controller → claude-supervisor | List sessions |
| POST | /api/1.0/sessions | attention-controller → claude-supervisor | Resume a session |
| GET | /api/1.0/sessions/{sessionID} | attention-controller → claude-supervisor | Probe one session |
| GET | /api/1.0/sessions/{sessionID}/pane | attention-controller → claude-supervisor | Resolve the session's WezTerm pane (dtach-aware) |
| POST | /api/1.0/sessions/{sessionID}/answer | attention-controller → claude-supervisor | Deliver an answer |
| POST | /api/1.0/sessions/{sessionID}/message | attention-controller → claude-supervisor | Post a turn |
| GET | /api/1.0/sweep/subjects | attention-controller → claude-supervisor | List sweep subjects |
| GET | /api/1.0/sweep/verdict | attention-controller → claude-supervisor | Read a gate verdict |
| POST | /api/1.0/sweep/wake | attention-controller → claude-supervisor | Wake a subject's manager (the Go wake; replaces the deleted `manager-wake.py`) |
| GET | /api/1.0/panes | attention-controller → claude-supervisor (serving side pending) | List panes |
| POST | /api/1.0/panes/{paneID}/activate | attention-controller → claude-supervisor (serving side pending) | Activate a pane |
| GET | /api/1.0/panes/{paneID}/text | attention-controller → claude-supervisor (serving side pending) | Read a pane's text |
| POST | /api/1.0/panes/{paneID}/text | attention-controller → claude-supervisor (serving side pending) | Type into a pane |
<!-- interaction-table:end -->

Non-HTTP channels are listed below. They are not part of the route contract; they are read by the grep probes in the same test and by `One Writer Owns the attention and worker-manager State Folders`.

<!-- interaction-channels:start -->
| Channel | Owner | Status |
|---------|-------|--------|
| `~/.claude/state/attention` | attention-controller | Converging — three writers until the sibling task lands |
| `~/.claude/state/worker-manager` | claude-supervisor | Converging — two writers until the sibling task lands |
| `~/.claude/state/command-approval` | attention-controller | Single writer (`cmd/approve-run`); no reader in either repo |
| subprocess exec | none | No exec of one binary by the other, either direction |
<!-- interaction-channels:end -->

## License

BSD-style license. See [LICENSE](LICENSE) file for details.
