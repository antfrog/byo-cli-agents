# byo-cli-agents

[![Build](https://img.shields.io/github/actions/workflow/status/antfrog/byo-cli-agents/image.yaml?branch=main&label=build)](https://github.com/antfrog/byo-cli-agents/actions/workflows/image.yaml)
[![Lint](https://img.shields.io/github/actions/workflow/status/antfrog/byo-cli-agents/lint.yaml?branch=main&label=lint)](https://github.com/antfrog/byo-cli-agents/actions/workflows/lint.yaml)
[![GHCR](https://ghcr-badge.egpl.dev/antfrog/byo-cli-agents/latest_tag?label=ghcr&color=%23007ec6)](https://github.com/antfrog/byo-cli-agents/pkgs/container/byo-cli-agents)
[![Go Version](https://img.shields.io/github/go-mod/go-version/antfrog/byo-cli-agents)](go.mod)
[![License](https://img.shields.io/github/license/antfrog/byo-cli-agents)](LICENSE)

English | [한국어](README.ko.md) | [日本語](README.ja.md)

Run OAuth-authenticated coding CLIs as Bring Your Own (BYO) **A2A (Agent-to-Agent)** agents in Kubernetes.

`byo-cli-agents` exposes CLI-based agents over the A2A text chat protocol (currently integrated with [kagent](https://kagent.dev/) BYO agents and supporting the [Antigravity CLI (`agy`)](https://antigravity.google/docs/install/?tab=cli), [Claude Code (`claude`)](https://code.claude.com/docs), and [OpenAI Codex CLI (`codex`)](https://github.com/openai/codex) backends).

---

## How It Works

The same `debian:bookworm-slim` container image runs in two roles: **Actor** and **Runner**.

```mermaid
flowchart LR
    K["kagent (A2A)"] -->|"A2A text chat"| A["Actor (byo-cli-agents actor)"]
    A -->|"HTTP POST /v1/turn + placeholder token"| E["Agent Substrate Egress"]
    E -->|"Replaces with RUNNER_TOKEN"| R["Runner (byo-cli-agents runner)"]
    R -->|"Selected backend (RUNNER_BACKEND)"| CLI["OAuth CLI (/opt/agy/agy, /opt/claude/claude, or /opt/codex/codex)"]
```

1. **Actor (`byo-cli-agents actor`)** — Runs as your kagent BYO A2A agent. It is backend-agnostic: it receives text messages over A2A, tracks the session ID per context, and forwards each turn to `RUNNER_URL`.
2. **Runner (`byo-cli-agents runner`)** — Runs on a private network. Its common layer validates `RUNNER_TOKEN`, enforces single-turn concurrency (`429`), turn timeouts (`504`), per-context workspace isolation, bounded stderr failure logging, and OAuth login detection (`428`). The CLI driver selected via `RUNNER_BACKEND` (`agy`, `claude`, or `codex`; default `agy`) executes the installed CLI in an isolated OAuth-only environment (`HOME`, `PATH`, `LANG=C.UTF-8`, plus optional `CLAUDE_CODE_OAUTH_TOKEN` for `claude`).
3. **Installers (`/usr/local/bin/install-agy`, `/usr/local/bin/install-claude`, `/usr/local/bin/install-codex`)** — Run in an init container alongside the Runner so CLI binaries stay decoupled from the runtime image. On pod startup, each installer resolves the latest (or pinned) official release, verifies its cryptographic checksum and version, and installs it to `/opt/<backend>/<bin>`.

---

## Requirements

- **kagent**: `1.0.1`
- **Agent Substrate**: `1.0.0`
- **Platform**: `linux/amd64` (glibc runtime based on `debian:bookworm-slim`)
- **Container user**: runs as UID/GID `1000:1000`

---

## Deployment

### 1. Deploy the Runner

Run the container image on a **private network** with the `runner` argument:

- **Init container (`agy` backend)**: Use the same image with entrypoint `/usr/local/bin/install-agy`. Mount a shared writable volume at `/opt/agy` in both the init container and the Runner container.
  - By default (`AGY_VERSION` unset or `latest`), the installer checks Google's official release manifest on pod startup and installs or updates to the latest Antigravity CLI (skipping re-download if `/opt/agy/agy` already matches the target version).
  - To pin a specific release, set `AGY_VERSION` (for example, `1.5.25-4542227695927296`) together with the matching `AGY_SHA512` (and optionally `AGY_URL` for a custom HTTPS mirror).
- **Init container (`claude` backend)**: Use the same image with entrypoint `/usr/local/bin/install-claude`. Mount a shared writable volume at `/opt/claude` in both the init container and the Runner container.
  - By default (`CLAUDE_VERSION` unset or `latest`), the installer resolves the latest official Claude Code release (or `CLAUDE_VERSION=stable` for the stable channel), verifies its SHA-256 checksum from Anthropic's release manifest, and installs `/opt/claude/claude` (skipping re-download if already installed).
  - To pin a specific release, set `CLAUDE_VERSION` (for example, `2.1.332`), optionally with `CLAUDE_SHA256` (required if also setting `CLAUDE_URL`).
- **Init container (`codex` backend)**: Use the same image with entrypoint `/usr/local/bin/install-codex`. Mount a shared writable volume at `/opt/codex` in both the init container and the Runner container.
  - By default (`CODEX_VERSION` unset or `latest`), the installer resolves the latest official `openai/codex` GitHub release, verifies its SHA-256 digest from the release metadata, and installs `/opt/codex/codex` (skipping re-download if already installed; set optional `GITHUB_TOKEN` to avoid anonymous GitHub API rate limits).
  - To pin a specific release, set `CODEX_VERSION` (for example, `0.177.3`), optionally with `CODEX_SHA256` (providing both skips the GitHub API lookup; `CODEX_SHA256` is required when setting `CODEX_URL`).
- **Backend & paths**:
  - `RUNNER_BACKEND` selects the CLI backend: `agy` (default), `claude`, or `codex`.
  - Default paths per backend (all overridable via `RUNNER_HOME`, `RUNNER_WORKSPACE_DIR`, `RUNNER_CLI_BIN`):
    - `agy`: `/home/agy`, `/tmp/agy-workspaces`, `/opt/agy/agy`
    - `claude`: `/home/claude`, `/tmp/claude-workspaces`, `/opt/claude/claude`
    - `codex`: `/home/codex`, `/tmp/codex-workspaces`, `/opt/codex/codex`
- **Writable directories**: Mount writable persistent storage for `RUNNER_HOME` and writable storage for `RUNNER_WORKSPACE_DIR` (under `/tmp` by default), owned by or writable by UID/GID `1000`.
- **Authentication token**: Set `RUNNER_TOKEN` from a Kubernetes Secret (must be at least **32 bytes**).
- **Port & health check**: The Runner listens on port `8080` and exposes `GET /readyz` (returns HTTP `204` when the HTTP server is up).

### 2. Sign In (OAuth)

The Runner authenticates using an OAuth session (no API keys such as `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, or `CODEX_API_KEY` are used or forwarded to CLI subprocesses).

#### Antigravity (`RUNNER_BACKEND=agy`)

Sign in as the account owner from inside the Runner pod:

```sh
kubectl exec -it deployment/agy -- env HOME=/home/agy /opt/agy/agy acp --login
```

#### Claude Code (`RUNNER_BACKEND=claude`)

Either sign in interactively inside the Runner pod (credentials persist in `/home/claude/.claude`):

```sh
kubectl exec -it deployment/claude -- env HOME=/home/claude /opt/claude/claude auth login
```

Or, for headless environments without a browser in the pod, generate a long-lived OAuth token on a machine with a browser via `claude setup-token` and inject it into the Runner container as a Kubernetes Secret named `CLAUDE_CODE_OAUTH_TOKEN`.

#### Codex CLI (`RUNNER_BACKEND=codex`)

Sign in inside the headless Runner pod using the OAuth Device Code flow (credentials persist in `/home/codex/.codex/auth.json`):

```sh
kubectl exec -it deployment/codex -- env HOME=/home/codex /opt/codex/codex login --device-auth
```

*(Replace the deployment name and paths above if customized.)*

> **Note:** If `RUNNER_HOME` is wiped or recreated (and `CLAUDE_CODE_OAUTH_TOKEN` is not configured), you will need to sign in again. Unauthenticated turns return HTTP `428 Precondition Required`.

### 3. Deploy the Actor (kagent BYO Agent)

Configure your kagent BYO agent to use the same image with the `actor` argument:

- **Runner URL**: Set `RUNNER_URL` to the Runner's HTTP origin (for example, `http://agy-runner.default.svc.cluster.local:8080`).
- **Egress policy**: Configure the Agent Substrate egress policy to replace the Actor's placeholder `Authorization` bearer header with the Runner's `RUNNER_TOKEN` Secret for that origin.
- **Instructions**: When the AgentTemplate sets `systemPrompt`, the Actor prepends it to the first turn of each conversation (sharing the 16 KiB limit on that turn).
- **Paths**: The Actor reads kagent's bootstrap configuration from `/config` and stores per-context session IDs under `/data/sessions`.

### Configuration Summary

| Component | Argument / Entrypoint | Environment Variables | Volumes / Paths | Network |
| --- | --- | --- | --- | --- |
| **Init container (`agy`)** | `/usr/local/bin/install-agy` | `AGY_VERSION` (optional, default `latest`), `AGY_SHA512` (optional; required for older pinned versions or `AGY_URL`), `AGY_URL` (optional), `AGY_INSTALL_DIR` (optional, default `/opt/agy`) | `/opt/agy` (writable, shared with Runner) | Outbound HTTPS to Google |
| **Init container (`claude`)** | `/usr/local/bin/install-claude` | `CLAUDE_VERSION` (optional, default `latest`; supports `stable` or semver), `CLAUDE_SHA256` (optional; required for `CLAUDE_URL`), `CLAUDE_URL` (optional), `CLAUDE_INSTALL_DIR` (optional, default `/opt/claude`) | `/opt/claude` (writable, shared with Runner) | Outbound HTTPS to Anthropic (`downloads.claude.ai`) |
| **Init container (`codex`)** | `/usr/local/bin/install-codex` | `CODEX_VERSION` (optional, default `latest`), `CODEX_SHA256` (optional; required for `CODEX_URL`), `CODEX_URL` (optional), `CODEX_INSTALL_DIR` (optional, default `/opt/codex`), `GITHUB_TOKEN` (optional) | `/opt/codex` (writable, shared with Runner) | Outbound HTTPS to GitHub (`openai/codex`) |
| **Runner** | `runner` | `RUNNER_TOKEN` (Secret, ≥ 32 bytes), `RUNNER_BACKEND` (optional, `agy` \| `claude` \| `codex`, default `agy`), `RUNNER_HOME` (optional), `RUNNER_WORKSPACE_DIR` (optional), `RUNNER_CLI_BIN` (optional), `CLAUDE_CODE_OAUTH_TOKEN` (optional Secret for `claude`) | `/opt/<backend>` (from init), `/home/<backend>` (persistent writable), `/tmp` (writable) | Listens on `:8080` (`GET /readyz`, `POST /v1/turn`) |
| **Actor** | `actor` | `RUNNER_URL` | `/config` (kagent bootstrap), `/data` (session state) | A2A via kagent; egress to Runner via Substrate |

---

## Security & Limitations

- **OAuth-only, isolated environment**: CLI subprocesses receive only `HOME`, `PATH`, and `LANG=C.UTF-8` (plus `CLAUDE_CODE_OAUTH_TOKEN` when explicitly configured for `claude`)—API keys (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `CODEX_API_KEY`, etc.) and `RUNNER_TOKEN` are never inherited. Restrict access to the signed-in account owner only.
- **Text-only**: Text messages only (prompts up to 16 KiB, replies up to 256 KiB, 2-minute timeout per turn).
- **One turn at a time**: The Runner processes a single turn concurrently; overlapping requests return HTTP `429`.
- **Safe read-only/plan defaults**: Backends run in non-destructive modes—`agy` runs in `plan` mode and automatically declines ACP tool/permission requests; `claude` runs with `--tools "" --strict-mcp-config --disable-slash-commands --permission-mode plan`; `codex` runs with `-a never -s read-only exec --json --skip-git-repo-check` (read-only sandbox, never approving writes/escalations, web search disabled).
- **Terms of service**: The container image contains only this runtime and installer scripts—CLI binaries are downloaded directly from their official providers at pod startup. Use of each CLI is subject to its provider's terms: [Google's Terms of Service](https://antigravity.google/terms) (Antigravity), [Anthropic's Consumer Terms of Service](https://www.anthropic.com/legal/consumer-terms) (Claude Code), and [OpenAI's Terms of Use](https://openai.com/policies/terms-of-use) (Codex CLI). Review each provider's restrictions on using consumer subscription OAuth credentials with remote/automated harnesses before deploying.

---

## Development & Release

### Local Build & Test

```sh
# Run unit tests
go test -mod=readonly ./...

# Build the container image
docker buildx build --platform linux/amd64 --load -t byo-cli-agents:local .

# Smoke-test the CLI installers
docker run --rm --entrypoint /usr/local/bin/install-agy byo-cli-agents:local
docker run --rm --entrypoint /usr/local/bin/install-claude byo-cli-agents:local
docker run --rm --entrypoint /usr/local/bin/install-codex byo-cli-agents:local
```

### CI & Publishing

- **Pull requests and `main` pushes** automatically run the `linux/amd64` image build, Go tests, CLI installer verification, and lint checks (`gofmt`, `go vet`, `shellcheck`).
- **Releases** are triggered by pushing a `vMAJOR.MINOR.PATCH` tag on a commit from `main`. GitHub Actions publishes the image to `ghcr.io/antfrog/byo-cli-agents` using the repository's `GITHUB_TOKEN`.
- **Maintainer checklist**:
  - Restrict creating and updating `v*` tags to maintainers.
  - Make the GHCR package public after the first publish.
  - Pin deployments to the image digest printed in the workflow summary.

---

## License

Feel free to use this project commercially, modify it, and share it under the [Apache License 2.0](LICENSE).

If this project helped you, buy me a coffee. ☕ It's entirely optional.
