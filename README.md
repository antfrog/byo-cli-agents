# byo-cli-agents

[![Build](https://img.shields.io/github/actions/workflow/status/antfrog/byo-cli-agents/image.yaml?branch=main&label=build)](https://github.com/antfrog/byo-cli-agents/actions/workflows/image.yaml)
[![Lint](https://img.shields.io/github/actions/workflow/status/antfrog/byo-cli-agents/lint.yaml?branch=main&label=lint)](https://github.com/antfrog/byo-cli-agents/actions/workflows/lint.yaml)
[![GHCR](https://ghcr-badge.egpl.dev/antfrog/byo-cli-agents/latest_tag?label=ghcr&color=%23007ec6)](https://github.com/antfrog/byo-cli-agents/pkgs/container/byo-cli-agents)
[![Go Version](https://img.shields.io/github/go-mod/go-version/antfrog/byo-cli-agents)](go.mod)
[![License](https://img.shields.io/github/license/antfrog/byo-cli-agents)](LICENSE)

English | [한국어](README.ko.md) | [日本語](README.ja.md)

Run OAuth-authenticated coding CLIs as Bring Your Own (BYO) **A2A (Agent-to-Agent)** agents in Kubernetes.

`byo-cli-agents` exposes CLI-based agents over the A2A text chat protocol (currently integrated with [kagent](https://kagent.dev/) BYO agents and supporting the [Antigravity CLI (`agy`)](https://antigravity.google/docs/install/?tab=cli) backend, with a pluggable Runner backend interface for additional OAuth-authenticated CLIs).

---

## How It Works

The same `debian:bookworm-slim` container image runs in two roles: **Actor** and **Runner**.

```mermaid
flowchart LR
    K["kagent (A2A)"] -->|"A2A text chat"| A["Actor (byo-cli-agents actor)"]
    A -->|"HTTP POST /v1/turn + placeholder token"| E["Agent Substrate Egress"]
    E -->|"Replaces with RUNNER_TOKEN"| R["Runner (byo-cli-agents runner)"]
    R -->|"Selected backend (RUNNER_BACKEND)"| CLI["OAuth CLI (e.g. /opt/agy/agy)"]
```

1. **Actor (`byo-cli-agents actor`)** — Runs as your kagent BYO A2A agent. It is backend-agnostic: it receives text messages over A2A, tracks the session ID per context, and forwards each turn to `RUNNER_URL`.
2. **Runner (`byo-cli-agents runner`)** — Runs on a private network. Its common layer validates `RUNNER_TOKEN`, enforces single-turn concurrency (`429`), turn timeouts (`504`), per-context workspace isolation, bounded stderr failure logging, and OAuth login detection (`428`). The CLI driver selected via `RUNNER_BACKEND` (default `agy`) executes the installed CLI in an isolated OAuth-only environment (`HOME`, `PATH`, `LANG=C.UTF-8`).
3. **Installers (e.g., `/usr/local/bin/install-agy`)** — Run in an init container alongside the Runner so CLI binaries stay decoupled from the runtime image. On pod startup, `install-agy` resolves the latest official Antigravity CLI release from Google (or a pinned version via `AGY_VERSION`), verifies its SHA-512 checksum and version, and installs it to `/opt/agy/agy`.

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
- **Backend & paths**:
  - `RUNNER_BACKEND` selects the CLI backend (default: `agy`).
  - `RUNNER_HOME` (default `/home/agy`), `RUNNER_WORKSPACE_DIR` (default `/tmp/agy-workspaces`), and `RUNNER_CLI_BIN` (default `/opt/agy/agy`) can be overridden per deployment.
- **Writable directories**: Mount writable persistent storage for `RUNNER_HOME` (default `/home/agy`) and writable storage for `RUNNER_WORKSPACE_DIR` (under `/tmp` by default), owned by or writable by UID/GID `1000`.
- **Authentication token**: Set `RUNNER_TOKEN` from a Kubernetes Secret (must be at least **32 bytes**).
- **Port & health check**: The Runner listens on port `8080` and exposes `GET /readyz` (returns HTTP `204` when the HTTP server is up).

### 2. Sign In (OAuth)

The Runner authenticates using an OAuth session stored in `RUNNER_HOME` (no API keys are used or forwarded to CLI subprocesses). For the `agy` backend, sign in as the account owner from inside the Runner pod:

```sh
kubectl exec -it deployment/agy -- env HOME=/home/agy /opt/agy/agy acp --login
```

*(Replace `deployment/agy` with your actual Runner deployment name, and adjust `HOME` / binary path if overridden.)*

> **Note:** If `RUNNER_HOME` is wiped or recreated, you will need to sign in again. Unauthenticated turns return HTTP `428 Precondition Required`.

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
| **Runner** | `runner` | `RUNNER_TOKEN` (Secret, ≥ 32 bytes), `RUNNER_BACKEND` (optional, default `agy`), `RUNNER_HOME` (optional, default `/home/agy`), `RUNNER_WORKSPACE_DIR` (optional, default `/tmp/agy-workspaces`), `RUNNER_CLI_BIN` (optional, default `/opt/agy/agy`) | `/opt/agy` (from init), `/home/agy` (persistent writable), `/tmp` (writable) | Listens on `:8080` (`GET /readyz`, `POST /v1/turn`) |
| **Actor** | `actor` | `RUNNER_URL` | `/config` (kagent bootstrap), `/data` (session state) | A2A via kagent; egress to Runner via Substrate |

---

## Security & Limitations

- **OAuth-only, isolated environment**: CLI subprocesses receive only `HOME`, `PATH`, and `LANG=C.UTF-8`—no API keys or Runner secrets are inherited. Restrict access to the signed-in account owner only.
- **Text-only**: Text messages only (prompts up to 16 KiB, replies up to 256 KiB, 2-minute timeout per turn).
- **One turn at a time**: The Runner processes a single turn concurrently; overlapping requests return HTTP `429`.
- **Safe read-only/plan defaults**: Backends run in non-destructive modes—for example, `agy` runs in `plan` mode and automatically declines ACP tool/permission requests.
- **Terms of service**: The container image contains only this runtime and installer scripts—CLI binaries are downloaded directly from their official providers at pod startup. Use of Antigravity is subject to [Google's Terms of Service](https://antigravity.google/terms).

---

## Development & Release

### Local Build & Test

```sh
# Run unit tests
go test -mod=readonly ./...

# Build the container image
docker buildx build --platform linux/amd64 --load -t byo-cli-agents:local .

# Smoke-test the Antigravity CLI installer
docker run --rm --entrypoint /usr/local/bin/install-agy byo-cli-agents:local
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
