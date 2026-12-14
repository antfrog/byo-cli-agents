# byo-cli-agents

[![Build](https://img.shields.io/github/actions/workflow/status/antfrog/byo-cli-agents/image.yaml?branch=main&label=build)](https://github.com/antfrog/byo-cli-agents/actions/workflows/image.yaml)
[![Lint](https://img.shields.io/github/actions/workflow/status/antfrog/byo-cli-agents/lint.yaml?branch=main&label=lint)](https://github.com/antfrog/byo-cli-agents/actions/workflows/lint.yaml)
[![GHCR](https://ghcr-badge.egpl.dev/antfrog/byo-cli-agents/latest_tag?label=ghcr&color=%23007ec6)](https://github.com/antfrog/byo-cli-agents/pkgs/container/byo-cli-agents)
[![Go Version](https://img.shields.io/github/go-mod/go-version/antfrog/byo-cli-agents)](go.mod)
[![License](https://img.shields.io/github/license/antfrog/byo-cli-agents)](LICENSE)

[English](README.md) | [한국어](README.ko.md) | 日本語

OAuth でサインインしたコーディング CLI を Kubernetes 上で BYO（Bring Your Own）**A2A（Agent-to-Agent）** エージェントとして実行するプロジェクトです。

`byo-cli-agents` は CLI ベースのエージェントを A2A テキストチャットプロトコルで提供します（現在は [kagent](https://kagent.dev/) の BYO エージェントランタイムと連携し、[Antigravity CLI (`agy`)](https://antigravity.google/docs/install/?tab=cli)、[Claude Code (`claude`)](https://code.claude.com/docs)、[OpenAI Codex CLI (`codex`)](https://github.com/openai/codex) の各バックエンドに対応しています）。

---

## 仕組み

1 つの `debian:bookworm-slim` ベースコンテナイメージが **Actor** と **Runner** の 2 つの役割で動作します。

```mermaid
flowchart LR
    K["kagent (A2A)"] -->|"A2A テキストチャット"| A["Actor (byo-cli-agents actor)"]
    A -->|"HTTP POST /v1/turn + プレースホルダートークン"| E["Agent Substrate Egress"]
    E -->|"RUNNER_TOKEN に置換"| R["Runner (byo-cli-agents runner)"]
    R -->|"選択されたバックエンド (RUNNER_BACKEND)"| CLI["OAuth CLI (/opt/agy/agy, /opt/claude/claude, /opt/codex/codex)"]
```

1. **Actor (`byo-cli-agents actor`)** — kagent の BYO A2A エージェントとして動作します。バックエンド非依存で、A2A 経由でテキストメッセージを受け取り、コンテキストごとのセッション ID を管理しながら各ターンを `RUNNER_URL` に転送します。
2. **Runner (`byo-cli-agents runner`)** — プライベートネットワーク上で動作します。共通レイヤーで `RUNNER_TOKEN` 検証、同時 1 ターン制御（`429`）、ターンタイムアウト（`504`）、コンテキスト別ワークスペース隔離、失敗時の stderr tail ログ出力、OAuth 未ログイン検知（`428`）を担います。`RUNNER_BACKEND`（`agy`、`claude`、`codex`、デフォルト `agy`）で選択された CLI ドライバーが、隔離された OAuth 専用環境（`HOME`、`PATH`、`LANG=C.UTF-8`、および `claude` 選択時の任意 `CLAUDE_CODE_OAUTH_TOKEN`）で CLI を実行します。
3. **インストーラー（`/usr/local/bin/install-agy`、`/usr/local/bin/install-claude`、`/usr/local/bin/install-codex`）** — CLI バイナリをランタイムイメージから分離するため、Runner と同じ Pod 内の init コンテナで実行します。Pod 起動時に各インストーラーが公式の最新（または指定）リリースを取得し、チェックサムとバージョンを検証した上で `/opt/<backend>/<bin>` に配置します。

---

## 動作要件

- **kagent**: `1.0.1`
- **Agent Substrate**: `1.0.0`
- **プラットフォーム**: `linux/amd64`（`debian:bookworm-slim` ベースの glibc ランタイム）
- **コンテナユーザー**: UID/GID `1000:1000` で実行

---

## デプロイ手順

### 1. Runner をデプロイする

コンテナイメージを**プライベートネットワーク**上で `runner` 引数を指定して実行します。

- **Init コンテナ（`agy` バックエンド）**: 同じイメージをエントリポイント `/usr/local/bin/install-agy` で実行します。init コンテナと Runner コンテナの両方に、書き込み可能な共有ボリュームを `/opt/agy` としてマウントしてください。
  - デフォルト（`AGY_VERSION` 未設定または `latest`）では、Pod 起動時に Google の公式リリースマニフェストを確認し、最新の Antigravity CLI をインストールまたは更新します（`/opt/agy/agy` がすでに対象バージョンと一致する場合は再ダウンロードをスキップします）。
  - 特定バージョンに固定する場合は、`AGY_VERSION`（例: `1.5.25-4542227695927296`）と対応する `AGY_SHA512` を設定してください（カスタム HTTPS ミラーを使う場合は `AGY_URL` も指定できます）。
- **Init コンテナ（`claude` バックエンド）**: 同じイメージをエントリポイント `/usr/local/bin/install-claude` で実行します。init コンテナと Runner コンテナの両方に、書き込み可能な共有ボリュームを `/opt/claude` としてマウントしてください。
  - デフォルト（`CLAUDE_VERSION` 未設定または `latest`）では Anthropic 公式リリースチャンネルから最新の Claude Code を取得します（`CLAUDE_VERSION=stable` で安定版チャンネルも指定可能）。リリースマニフェストの SHA-256 チェックサムを検証した上で `/opt/claude/claude` に配置します（すでに対象バージョンなら再ダウンロードをスキップします）。
  - 特定バージョンに固定する場合は `CLAUDE_VERSION`（例: `2.1.332`）を指定してください（`CLAUDE_SHA256` は任意ですが、`CLAUDE_URL` を指定する場合は必須です）。
- **Init コンテナ（`codex` バックエンド）**: 同じイメージをエントリポイント `/usr/local/bin/install-codex` で実行します。init コンテナと Runner コンテナの両方に、書き込み可能な共有ボリュームを `/opt/codex` としてマウントしてください。
  - デフォルト（`CODEX_VERSION` 未設定または `latest`）では `openai/codex` の公式 GitHub リリースから最新版を取得し、リリースメタデータの SHA-256 ダイジェストを検証した上で `/opt/codex/codex` に配置します（すでに対象バージョンなら再ダウンロードをスキップします。匿名 GitHub API のレート制限を回避するため任意で `GITHUB_TOKEN` を設定できます）。
  - 特定バージョンに固定する場合は `CODEX_VERSION`（例: `0.177.3`）を指定してください（`CODEX_SHA256` を併用すると GitHub API 問い合わせをスキップできます。`CODEX_URL` を指定する場合は `CODEX_SHA256` が必須です）。
- **バックエンドとパス設定**:
  - `RUNNER_BACKEND` で CLI バックエンドを選択します（`agy` デフォルト、`claude`、または `codex`）。
  - バックエンド別のデフォルトパス（いずれも `RUNNER_HOME`、`RUNNER_WORKSPACE_DIR`、`RUNNER_CLI_BIN` で上書き可能）:
    - `agy`: `/home/agy`, `/tmp/agy-workspaces`, `/opt/agy/agy`
    - `claude`: `/home/claude`, `/tmp/claude-workspaces`, `/opt/claude/claude`
    - `codex`: `/home/codex`, `/tmp/codex-workspaces`, `/opt/codex/codex`
- **書き込み可能なディレクトリ**: `RUNNER_HOME` には永続ストレージを、`RUNNER_WORKSPACE_DIR`（デフォルト `/tmp` 配下）には書き込み可能なストレージをマウントしてください（UID/GID `1000` から書き込み可能である必要があります）。
- **認証トークン**: Kubernetes Secret から `RUNNER_TOKEN` を設定してください（**32 バイト以上**が必要です）。
- **ポートとヘルスチェック**: Runner はポート `8080` で待ち受け、`GET /readyz` を提供します（HTTP サーバー稼働時に `204` を返します）。

### 2. OAuth サインイン

Runner は API キー（`ANTHROPIC_API_KEY`、`OPENAI_API_KEY`、`CODEX_API_KEY` など）を使用せず、CLI サブプロセスにも渡しません。

#### Antigravity (`RUNNER_BACKEND=agy`)

Runner の Pod 内でアカウント所有者としてサインインしてください。

```sh
kubectl exec -it deployment/agy -- env HOME=/home/agy /opt/agy/agy acp --login
```

#### Claude Code (`RUNNER_BACKEND=claude`)

Runner の Pod 内で対話的にサインインする（認証情報は `/home/claude/.claude` に保存されます）:

```sh
kubectl exec -it deployment/claude -- env HOME=/home/claude /opt/claude/claude auth login
```

または、Pod 内にブラウザがないヘッドレス環境では、ブラウザが使えるローカル端末で `claude setup-token` を実行して長期有効な OAuth トークンを発行し、Runner コンテナに `CLAUDE_CODE_OAUTH_TOKEN` Kubernetes Secret として設定することもできます。

#### Codex CLI (`RUNNER_BACKEND=codex`)

ブラウザのない Runner Pod 内で OAuth Device Code フローによりサインインしてください（認証情報は `/home/codex/.codex/auth.json` に保存されます）:

```sh
kubectl exec -it deployment/codex -- env HOME=/home/codex /opt/codex/codex login --device-auth
```

*（Deployment 名やパスは実際のデプロイ構成に合わせて置き換えてください。）*

> **注意:** `RUNNER_HOME` が初期化・再作成された場合（`CLAUDE_CODE_OAUTH_TOKEN` 未設定時）は、再度サインインが必要です。未サインイン状態のリクエストは HTTP `428 Precondition Required` を返します。

### 3. Actor（kagent BYO エージェント）をデプロイする

kagent の BYO エージェントで、同じイメージを `actor` 引数を指定して実行するよう設定します。

- **Runner URL**: `RUNNER_URL` に Runner の HTTP オリジンを設定してください（例: `http://agy-runner.default.svc.cluster.local:8080`）。
- **Egress ポリシー**: Agent Substrate の egress ポリシーを設定し、該当オリジン宛のリクエストに含まれるプレースホルダーの `Authorization` Bearer ヘッダーを、Runner 用の `RUNNER_TOKEN` Secret に置き換えるようにしてください。
- **指示**: AgentTemplate に `systemPrompt` を設定すると、Actor は各会話の最初のターンにのみその指示を付けます（最初のターンは指示とメッセージの合計で最大 16 KiB）。
- **マウントパス**: Actor は `/config` から kagent のブートストラップ設定を読み込み、コンテキストごとのセッション ID を `/data/sessions` に保存します。

### 設定一覧

| コンポーネント | 引数 / エントリポイント | 環境変数 | ボリューム / パス | ネットワーク |
| --- | --- | --- | --- | --- |
| **Init コンテナ（`agy`）** | `/usr/local/bin/install-agy` | `AGY_VERSION`（任意、デフォルト `latest`）、`AGY_SHA512`（任意、過去バージョンの固定または `AGY_URL` 指定時は必須）、`AGY_URL`（任意）、`AGY_INSTALL_DIR`（任意、デフォルト `/opt/agy`） | `/opt/agy`（書き込み可、Runner と共有） | Google へのアウトバウンド HTTPS |
| **Init コンテナ（`claude`）** | `/usr/local/bin/install-claude` | `CLAUDE_VERSION`（任意、デフォルト `latest`、`stable` または semver 指定可）、`CLAUDE_SHA256`（任意、`CLAUDE_URL` 指定時は必須）、`CLAUDE_URL`（任意）、`CLAUDE_INSTALL_DIR`（任意、デフォルト `/opt/claude`） | `/opt/claude`（書き込み可、Runner と共有） | Anthropic（`downloads.claude.ai`）へのアウトバウンド HTTPS |
| **Init コンテナ（`codex`）** | `/usr/local/bin/install-codex` | `CODEX_VERSION`（任意、デフォルト `latest`）、`CODEX_SHA256`（任意、`CODEX_URL` 指定時は必須）、`CODEX_URL`（任意）、`CODEX_INSTALL_DIR`（任意、デフォルト `/opt/codex`）、`GITHUB_TOKEN`（任意） | `/opt/codex`（書き込み可、Runner と共有） | GitHub（`openai/codex`）へのアウトバウンド HTTPS |
| **Runner** | `runner` | `RUNNER_TOKEN`（Secret、32 バイト以上）、`RUNNER_BACKEND`（任意、`agy` \| `claude` \| `codex`、デフォルト `agy`）、`RUNNER_HOME`（任意）、`RUNNER_WORKSPACE_DIR`（任意）、`RUNNER_CLI_BIN`（任意）、`CLAUDE_CODE_OAUTH_TOKEN`（任意、`claude` 用 Secret） | `/opt/<backend>`（init と共有）、`/home/<backend>`（永続・書き込み可）、`/tmp`（書き込み可） | `:8080` で待機（`GET /readyz`, `POST /v1/turn`） |
| **Actor** | `actor` | `RUNNER_URL` | `/config`（kagent ブートストラップ）、`/data`（セッション状態） | kagent A2A、Substrate 経由で Runner へ送信 |

---

## セキュリティと制限事項

- **OAuth 専用・隔離された実行環境**: CLI サブプロセスには `HOME`、`PATH`、`LANG=C.UTF-8`（および `claude` で明示設定した場合のみ `CLAUDE_CODE_OAUTH_TOKEN`）のみが渡され、`ANTHROPIC_API_KEY`、`OPENAI_API_KEY`、`CODEX_API_KEY` などの API キーや `RUNNER_TOKEN` は継承されません。アクセスはサインイン済みアカウントの所有者のみに制限してください。
- **テキストのみ対応**: テキストメッセージのみ受け付けます（プロンプト最大 16 KiB、応答最大 256 KiB、1 ターンあたりタイムアウト 2 分）。
- **同時処理は 1 ターンのみ**: Runner は 1 度に 1 つのターンしか処理しません。重複するリクエストには HTTP `429` を返します。
- **安全な読み取り専用 / Plan デフォルト**: すべてのバックエンドは副作用を防ぐモードで動作します。`agy` は `plan` モードで動作して ACP の権限リクエストを自動拒否し、`claude` は `--tools "" --strict-mcp-config --disable-slash-commands --permission-mode plan` で組み込みツール・MCP サーバー・スラッシュコマンドをすべて無効化し、`codex` は `-a never -s read-only exec --json --skip-git-repo-check` により読み取り専用サンドボックス・承認ブロック・Web 検索無効で動作します。
- **利用規約**: コンテナイメージに含まれるのはこのランタイム本体とインストーラースクリプトのみです。CLI バイナリは Pod 起動時に公式提供元から直接ダウンロードされます。各 CLI の利用には提供元の利用規約が適用されます: [Google の利用規約](https://antigravity.google/terms)（Antigravity）、[Anthropic のコンシューマー利用規約](https://www.anthropic.com/legal/consumer-terms)（Claude Code）、[OpenAI の利用規約](https://openai.com/policies/terms-of-use)（Codex CLI）。コンシューマー向けサブスクリプション OAuth 認証情報をリモート／自動化ハーネスで利用する際の制限事項をデプロイ前にご確認ください。

---

## 開発とリリース

### ローカルビルド・テスト

```sh
# ユニットテストを実行
go test -mod=readonly ./...

# コンテナイメージをビルド
docker buildx build --platform linux/amd64 --load -t byo-cli-agents:local .

# CLI インストーラーのスモークテスト
docker run --rm --entrypoint /usr/local/bin/install-agy byo-cli-agents:local
docker run --rm --entrypoint /usr/local/bin/install-claude byo-cli-agents:local
docker run --rm --entrypoint /usr/local/bin/install-codex byo-cli-agents:local
```

### CI とイメージ公開

- **Pull Request および `main` へのプッシュ**では、`linux/amd64` イメージのビルド、Go テスト、CLI インストーラーの動作確認、リントチェック（`gofmt`, `go vet`, `shellcheck`）が自動実行されます。
- **リリース**は `main` ブランチのコミットに `vMAJOR.MINOR.PATCH` タグをプッシュすることで実行されます。GitHub Actions がリポジトリの `GITHUB_TOKEN` を使って `ghcr.io/antfrog/byo-cli-agents` にイメージを公開します。
- **メンテナー向けチェックリスト**:
  - `v*` タグの作成・更新権限はメンテナーのみに制限してください。
  - 初回公開後、GHCR パッケージを公開（public）に設定してください。
  - デプロイ時はワークフローサマリーに出力されるイメージダイジェスト（`@sha256:...`）で固定してください。

---

## ライセンス

このプロジェクトは [Apache License 2.0](LICENSE) の下で提供されています。商用利用・改変・再配布など自由にご利用いただけます。

役に立ったらコーヒーを一杯おごってもらえると嬉しいです。☕ もちろん完全に任意です！
