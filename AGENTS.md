# AGENTS.md

Guidelines for coding agents working in `byo-cli-agents`.

## Git Worktree Workflow (Required)

Always do all work inside a dedicated git worktree under `.worktrees/` (already ignored in `.gitignore`). Do **not** edit files or commit directly on the main checkout.

1. Fetch the latest `origin/main` and create a new worktree and branch:

   ```sh
   git fetch origin
   git worktree add -b <branch-name> .worktrees/<worktree-name> origin/main
   ```

2. Perform all file edits, builds, tests, commits, pushes, and PR creation from inside `.worktrees/<worktree-name>`.
3. Keep the root checkout clean on `main`.
4. After the PR is merged, clean up the worktree when appropriate:

   ```sh
   git worktree remove .worktrees/<worktree-name>
   ```

## Repository Overview

- `main.go` — CLI entrypoint (`byo-cli-agents actor|runner`) and shared request/response types & limits.
- `actor.go` — kagent BYO A2A actor server; manages `/data/sessions/<sha256(ContextID)>` and calls the runner at `RUNNER_URL`.
- `runner.go` — Private HTTP runner (`:8080`, `GET /readyz`, `POST /v1/turn`), `Backend` interface, config loading (`RUNNER_TOKEN`, `RUNNER_BACKEND`, `RUNNER_HOME`, `RUNNER_WORKSPACE_DIR`, `RUNNER_CLI_BIN`), isolated subprocess env, common `errLoginRequired` (`428`) mapping, and stderr tail logging.
- `backend_agy.go` — Antigravity CLI (`agy acp`) `Backend` implementation over JSON-RPC stdio.
- `backend_claude.go` — Claude Code CLI (`claude -p --output-format json`) `Backend` implementation with text-only safety flags and session resume/fallback.
- `backend_codex.go` — OpenAI Codex CLI (`codex -a never -s read-only exec --json`) `Backend` implementation with read-only sandbox, JSONL streaming, and thread resume/fallback.
- `bridge_test.go` — Go unit tests for ACP session handling, Claude Code backend, Codex CLI backend, runner backend abstraction, config/env isolation, and actor session handling.
- `Dockerfile` — Multi-stage `linux/amd64` image (`golang` build + `debian:bookworm-slim` runtime as UID/GID `1000:1000`).
- `install-agy.sh` — Init-container script that downloads, SHA-512 verifies, and installs the Antigravity CLI to `/opt/agy/agy` (auto-detecting glibc/musl).
- `install-claude.sh` — Init-container script that downloads, SHA-256 verifies, and installs the Claude Code CLI to `/opt/claude/claude` (auto-detecting glibc/musl).
- `install-codex.sh` — Init-container script that downloads, SHA-256 verifies, and installs the OpenAI Codex CLI to `/opt/codex/codex`.
- `.github/workflows/image.yaml` — CI build/test verification on PRs & `main`, and GHCR image publishing on `vMAJOR.MINOR.PATCH` tags from `main`.
- `.github/workflows/lint.yaml` — CI lint checks (`gofmt`, `go vet`, `shellcheck`) on PRs & `main`.

## Verification

Run the relevant checks from inside your worktree before opening or updating a PR:

```sh
# Go formatting, vet, and unit tests
gofmt -l .
go vet -mod=readonly ./...
go test -mod=readonly ./...

# Shell script lint (when installer scripts change)
shellcheck install-agy.sh install-claude.sh install-codex.sh

# Container image build (when Dockerfile, Go code, or installer scripts change)
docker buildx build --platform linux/amd64 --load -t byo-cli-agents:local .

# Installer smoke tests (when installer scripts or Dockerfile change)
docker run --rm --entrypoint /usr/local/bin/install-agy byo-cli-agents:local
docker run --rm --entrypoint /usr/local/bin/install-claude byo-cli-agents:local
docker run --rm --entrypoint /usr/local/bin/install-codex byo-cli-agents:local
```

## Documentation

- `README.md` (English) is the primary README, with translations in `README.ko.md` (Korean) and `README.ja.md` (Japanese).
- Whenever user-facing behavior, configuration, or deployment instructions change, update all three README files and keep their cross-language links intact.

## Safety & Releases

- Never commit credentials, Google account tokens, or `RUNNER_TOKEN` values.
- Target Pull Requests against `main`.
- Release tags (`vMAJOR.MINOR.PATCH`) must point to commits on `main`.
