# OpenVibely

[![Test](https://github.com/openvibely/openvibely/actions/workflows/test.yml/badge.svg)](https://github.com/openvibely/openvibely/actions/workflows/test.yml)
[![codecov](https://codecov.io/github/openvibely/openvibely/graph/badge.svg?token=VL6VTQEKR7)](https://codecov.io/github/openvibely/openvibely)
[![License: MIT](docs/badges/license-mit.svg)](LICENSE)

## Run coding agents at scale across your projects

Coding agents do the work. OpenVibely runs the operation.

OpenVibely is a BYOK agentic development environment with its own harness that connects directly to your model provider. It coordinates parallel work across projects, keeps long-running efforts moving, and gives you one place to review the results.

Built-in Native and GitHub SDLC automations inspect each project for product gaps, bugs, performance opportunities, and redundant code. They propose what to build or improve, wait for approval, and send approved work to coding agents.

OpenVibely does not just work through your backlog. It helps discover what should come next and continuously moves each project toward its vision.

Each project keeps its own code, context, history, memory, agents, and workflows while OpenVibely gives you one place to manage the entire operation. Scale development output without scaling coordination overhead.

Use the desktop app, self-host a single Go binary with SQLite, or run it on a VPS or with Docker.

https://github.com/user-attachments/assets/0eb135ec-bd88-4031-86dc-5ec3d0ffaef5

## A Dependable Engineering System

Keep the agents you already trust. Add the structure that turns separate runs into a dependable engineering system.

### Individual Coding Agents

Excellent at the task in front of them. Give an agent a problem and it can write, debug, explain, and review code.

- Focused execution within a working session
- Direct interaction with code and development tools
- Strong results from a clear, current request

### OpenVibely

Built to manage what happens across tasks and projects. Turn individual agent runs into persistent, coordinated engineering work.

- A backlog with ownership, state, history, and evidence
- Parallel agents running across projects and coordinated around clear outcomes
- Goals, schedules, and task chains that keep work moving
- Native and GitHub SDLC automations that find and advance valuable work
- Project memory and reusable skills that carry forward
- Review workflows and alerts when judgment is needed

## Documentation

Full user and operator documentation lives at <a href="https://docs.openvibely.ai" target="_blank" rel="noopener noreferrer">docs.openvibely.ai</a>.

Useful starting points:

- <a href="https://docs.openvibely.ai/features-overview" target="_blank" rel="noopener noreferrer">Features Overview</a>
- <a href="https://docs.openvibely.ai/quickstart" target="_blank" rel="noopener noreferrer">Quickstart</a>
- <a href="https://docs.openvibely.ai/first-time-setup" target="_blank" rel="noopener noreferrer">First-Time Setup</a>
- <a href="https://docs.openvibely.ai/deployment" target="_blank" rel="noopener noreferrer">Deployment</a>
- <a href="https://docs.openvibely.ai/configuration" target="_blank" rel="noopener noreferrer">Configuration</a>

## What OpenVibely Provides

| Capability | Product Outcome |
|---|---|
| Multi-project operations | Run coding agents across projects while keeping each repository's context, work, memory, schedules, and integrations separate. |
| Autonomous SDLC | Use [Native](./docs/openvibely-native-autonomous-sdlc-user-guide.md) or [GitHub](./docs/github-autonomous-sdlc-user-guide.md) automation to inspect projects for vision gaps, bugs, performance opportunities, and redundant code; propose findings for approval and start implementation when approved. |
| Project computers | Optional Linux desktops and browsers for selected tasks, with live previews, file sharing, and separate task profiles. Uses the Docker CLI for local provisioning; see [Docker and Rancher setup by OS](docs/project-setup-user-guide.md#container-setup-by-operating-system) and validation status. |
| Parallel task execution | Queue coding work, run tasks concurrently, stream progress, inspect logs and threads, and decide what ships. |
| Continued execution | Use goals, schedules, and task chains to keep longer efforts moving across agent runs. |
| Reviewable changes | Use isolated Git worktrees and GitHub issue-to-PR workflows so AI output becomes visible diffs, pull requests, and review follow-ups rather than hidden edits. |
| Reusable agent profiles | Capture system prompts, tools, skills, plugins, permissions, routing hints, and lifecycle behavior as reusable worker profiles. |
| Memory curation | Autonomously create, recall, update, and consolidate durable project memory so repeated context does not have to be re-explained. |
| Skill curation | Learn from completed work and improve reusable standalone or agent-owned skills for future tasks. |
| Automation Graphs | Build project-scoped graphs from schedules, Tasks and Agents, Native approvals, GitHub actions, and outcomes; save them into real resources and watch current state on the Live graph. |
| Chat-first planning | Explore fuzzy ideas, attach context, create tasks, and orchestrate work from a project-aware conversation. |
| External channels | Create, monitor, and proactively message through Slack, Telegram, Discord, Email, GitHub, inbound webhooks, and the REST API. |
| Model providers | Run with Anthropic, OpenAI, Ollama, OpenAI-compatible Chat Completions providers, or Mixture of Models virtual configs that combine reference models through an aggregator. |
| Operations footprint | Self-host a single Go binary with SQLite by default, plus optional Docker/VPS and desktop modes. |
| Visibility and control | Use live status, execution logs, thread history, changed files, review comments, alerts, and insights to keep AI work auditable. |

## Install OpenVibely (Recommended)

The hosted installers detect your operating system and amd64 or arm64 architecture automatically.

### macOS And Linux

Desktop app:

```bash
curl -fsSL https://openvibely.ai/install.sh | bash -s -- --variant desktop
```

Server:

```bash
curl -fsSL https://openvibely.ai/install.sh | bash -s -- --variant binary
```

### Windows PowerShell

Desktop app:

```powershell
& ([scriptblock]::Create((irm https://openvibely.ai/install.ps1))) -Variant desktop
```

Server:

```powershell
& ([scriptblock]::Create((irm https://openvibely.ai/install.ps1))) -Variant binary
```

See the <a href="https://docs.openvibely.ai/installation" target="_blank" rel="noopener noreferrer">Installation guide</a> for install locations, version pinning, replacement behavior, and every supported platform.

## Run From Source

Requires Go `1.27.5+`:

```bash
git clone https://github.com/openvibely/openvibely.git
cd openvibely
./start.sh
```

Open `http://localhost:3001`.

### Optional Developer Workflow

Live reload while editing Go, templ, HTML, CSS, or JS files:

```bash
make install-tools
make dev
```

Open `http://localhost:3001`.

## First-Time In-App Setup

After startup:

1. Connect an account in **Settings → Providers** (`/providers`) and choose a model.
2. (Optional) Configure agents in `/agents`.
3. Create a project (local path or GitHub URL).
4. Create tasks in `/tasks` or orchestrate from `/chat`.
5. Configure `/workers` if you need tighter capacity control.

For the full UI-first walkthrough, see <a href="https://docs.openvibely.ai/quickstart" target="_blank" rel="noopener noreferrer">Quickstart</a> and <a href="https://docs.openvibely.ai/first-time-setup" target="_blank" rel="noopener noreferrer">First-Time Setup</a>.

## Configuration

Set environment variables directly or place them in `.env` (loaded by `start.sh`).

The full environment-variable reference now lives in [`docs/environment.md`](./docs/environment.md), including runtime paths, built-in auth, OAuth callbacks, integration bootstrap variables, Git SSL settings, and deployment examples.

For broader operator guidance, see <a href="https://docs.openvibely.ai/configuration" target="_blank" rel="noopener noreferrer">Configuration</a>, <a href="https://docs.openvibely.ai/authentication" target="_blank" rel="noopener noreferrer">Authentication</a>, and <a href="https://docs.openvibely.ai/deployment" target="_blank" rel="noopener noreferrer">Deployment</a>.

### Video thumbnails

The server that stores a video saves a JPEG in `.ov-thumbnails` beside the original on the first preview request. Remote previews require an updated server. Install FFmpeg on the server for the video formats you use. The Docker image includes `ffmpeg-free`. macOS and Windows can also use their native thumbnail tools. If a decoder is unavailable, the play button still works for browser-supported videos.

## UI User Guides

The published documentation at <a href="https://docs.openvibely.ai" target="_blank" rel="noopener noreferrer">docs.openvibely.ai</a> is the canonical user guide.

In-repo user guides are also available in [`docs/user-guides.md`](./docs/user-guides.md), including:

- Channels: Slack, Telegram, Discord, Email, GitHub, and outbound message targets
- Pages: Project Setup, Providers, Agents, Workers, Tasks, Chat, Schedule, Automation Graphs
- Orchestration: task chains, swarm tasks, and Native or GitHub autonomous SDLC loops

## API and Swagger

Swagger UI:

- `http://localhost:3001/swagger/index.html` (when using `./start.sh`)

Example:

```bash
curl -X POST http://localhost:3001/api/chat/message \
  -F "message=Summarize the current task board" \
  -F "project_id=default"
```

See the <a href="https://docs.openvibely.ai/api-reference" target="_blank" rel="noopener noreferrer">API Reference</a> for details.

## Architecture: Shared Backend + Desktop Shell

OpenVibely uses a single Go backend for both deployment modes:

```text
cmd/
  server/             # Web/VPS/Docker entrypoint
  desktop/            # Wails desktop entrypoint
internal/
  config/             # Runtime config (server vs desktop mode)
  server/             # Reusable server bootstrap (Start → Instance)
  database/
  handler/
  llm/
  models/
  repository/
  service/
  testutil/
pkg/
start.sh
web/templates/
```

The `internal/server` package provides `Start(ctx, cfg) → (*Instance, error)` which wires the full backend (DB, repos, services, HTTP routes, workers, scheduler) and returns a running instance with its bound address and a shutdown handle.

- `cmd/server` uses `config.Load()` (server mode) and waits for OS signals.
- `cmd/desktop` uses `config.LoadWithMode(ModeDesktop)` which defaults to OS app-data directories for the DB, repos, and uploads, and defaults to port 3001 (override with `PORT`). The Wails WebView loads the backend URL.

Both modes share 100% of the backend code; no forking.

## Running Modes

### Web Server (local / VPS / Docker)

```bash
./start.sh              # Simple local build + run
make install-tools      # One-time setup for live reload tooling
make dev                # Live reload while editing
make build && make run  # Explicit production-style build + run
```

Config is env-driven (`PORT`, `DATABASE_PATH`, `PROJECT_REPO_ROOT`, etc.). See [`docs/environment.md`](./docs/environment.md) for the full reference.

On Linux, the web app's project **Choose Folder** button optionally requires `zenity` or `kdialog` and an accessible graphical desktop session on the machine running the server. The picker opens on that machine, not on a remote browser's machine. You can always enter the repository path manually when local-path mode is enabled. The desktop app uses Wails' native picker and needs neither tool. See the [project setup guide](./docs/project-setup-user-guide.md#option-b-local-path).

### Desktop App (Wails)

```bash
# Finder/Dock style app (no Terminal window)
make package-desktop-macos
open ./bin/OpenVibely.app

# Optional: direct binary run (from shell, shows terminal logs)
make build-desktop
./bin/openvibely-desktop
```

`OpenVibely.app` is the true desktop-launch experience on macOS. Running the raw `openvibely-desktop` executable from a shell is useful for debugging logs, but it will attach to Terminal.

Desktop mode defaults:

| Setting | Desktop default | Env override |
|---|---|---|
| Port | `3001` | `PORT` |
| DB path | Platform app-data directory (`~/Library/Application Support/OpenVibely` on macOS, `%LOCALAPPDATA%\OpenVibely` on Windows, `$XDG_DATA_HOME/openvibely` on Linux) | `DATABASE_PATH` or `OPENVIBELY_APP_DATA_DIR` |
| Repo root | `<platform app-data directory>/repos` | `PROJECT_REPO_ROOT` or `OPENVIBELY_APP_DATA_DIR` |
| Local repo paths | enabled | `OPENVIBELY_ENABLE_LOCAL_REPO_PATH` |

Desktop user data is stored outside the replaceable application install unit in the OS application-data directory. Updates and rollbacks replace only the signed OpenVibely `.app` bundle on macOS or desktop executable on Windows/Linux; databases, projects, memories, skills, agents, configuration, credentials, plugins, and other user data are never copied, replaced, deleted, or rolled back. All storage environment variables still work as explicit external overrides in desktop mode, but must resolve outside the install and backup boundaries.

### Docker

The default image is designed for the complete OpenVibely workflow:

| Image definition | Purpose | Contents |
|---|---|---|
| `Dockerfile` | Published OpenVibely server and coding-agent image | Fedora-based runtime with Go, Node.js/npm/Corepack/TypeScript, Python/pip/venv, Rust/cargo, Java/JDK, Ruby, Git, ripgrep, and native build tools |
| `Dockerfile-dev` | Developing OpenVibely itself | Live-reload environment with the repository source, Air, templ, Swagger, Go, Node.js, and rootless Podman |

The server executes coding agents in the same image, so `openvibely/openvibely` includes the language runtimes and build tools those agents need. Build and verify it with:

```bash
make docker-build
make docker-check-tools
```

The image runs as UID/GID `10001:10001`, so mounted `/data` storage must be writable by that user. See <a href="https://docs.openvibely.ai/deployment" target="_blank" rel="noopener noreferrer">Deployment</a> for storage setup and upgrade guidance, and [`docs/environment.md`](./docs/environment.md) for runtime configuration.

## OAuth by Mode

- **Server mode (VPS)**: Set `APP_BASE_URL` to your public origin. OAuth callbacks route to your hostname.
- **Desktop mode**: OAuth defaults to localhost callback flow. `APP_BASE_URL` is typically unset; the WebView uses localhost on port `3001` by default (override with `PORT`) and OAuth providers redirect back to localhost.
- **Troubleshooting**: If provider rejects localhost callbacks, set `OAUTH_REDIRECT_MODE=localhost_manual` and paste the callback URL manually.

## Development

```bash
go test ./... -count=1 -timeout 60s
make build
```

Common targets:

- `make dev`
- `make build`
- `make build-desktop`
- `make templ`
- `make assets` (rebuild embedded CSS/JS in `web/static/dist` from pinned downloads)
- `make assets-latest` (list pinned front-end packages with newer versions)
- `make swagger`
- `make run`
- `make clean`

## For AI Agents

Repository-specific guidance is app-managed under `.openvibely/` instead of root instruction markdown. Use the project skill index at `.openvibely/skills/SKILLS.md` and managed memory index at `.openvibely/memories/MEMORIES.md` through OpenVibely's normal skill and memory tooling.

## License

MIT

this is a test
