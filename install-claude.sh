#!/bin/sh
set -eu

RELEASE_BASE_URL='https://downloads.claude.ai/claude-code-releases'
INSTALL_DIR="${CLAUDE_INSTALL_DIR:-/opt/claude}"

fail() {
    printf 'install-claude: %s\n' "$1" >&2
    exit 1
}

detect_libc() {
    if [ -n "${CLAUDE_LIBC:-}" ]; then
        printf '%s\n' "$CLAUDE_LIBC"
        return 0
    fi
    if [ -e /lib/ld-musl-x86_64.so.1 ] || [ -e /lib/libc.musl-x86_64.so.1 ]; then
        printf 'musl\n'
    elif command -v ldd >/dev/null 2>&1 && ldd --version 2>&1 | grep -qi musl; then
        printf 'musl\n'
    else
        printf 'glibc\n'
    fi
}

LIBC=$(detect_libc)
case "$LIBC" in
    glibc)
        PLATFORM='linux-x64'
        ;;
    musl)
        PLATFORM='linux-x64-musl'
        ;;
    *)
        fail "unsupported CLAUDE_LIBC: $LIBC (expected glibc or musl)"
        ;;
esac

curl_https() {
    curl --fail --silent --show-error --location \
        --proto '=https' --proto-redir '=https' \
        --connect-timeout 15 --retry 3 --max-time 600 "$@"
}

validate_version() {
    case "$1" in
        '' | *[!0-9A-Za-z._-]* | -* | *- | .* | *. | *..* )
            return 1
            ;;
        [0-9]*.[0-9]*.[0-9]*)
            return 0
            ;;
        *)
            return 1
            ;;
    esac
}

validate_sha256() {
    case "$1" in
        '' | *[!0-9a-fA-F]*)
            return 1
            ;;
    esac
    [ "${#1}" -eq 64 ]
}

normalize_sha256() {
    printf '%s' "$1" | tr '[:upper:]' '[:lower:]'
}

parse_version_token() {
    # claude --version outputs e.g. "2.1.346 (Claude Code)"
    printf '%s\n' "$1" | awk 'NR == 1 { print $1 }'
}

parse_platform_checksum() {
    printf '%s' "$1" \
        | tr -d '\n\r\t' \
        | sed -n 's/.*"'"$2"'"[[:space:]]*:[[:space:]]*{[^{}]*"checksum"[[:space:]]*:[[:space:]]*"\([0-9a-fA-F]\{64\}\)".*/\1/p' \
        | head -n 1
}

fetch_channel_version() {
    channel_version=$(curl_https "${RELEASE_BASE_URL}/${1}" | tr -d '[:space:]')
    if ! validate_version "$channel_version"; then
        fail "invalid version returned for release channel '${1}'"
    fi
    printf '%s\n' "$channel_version"
}

fetch_manifest_checksum() {
    manifest_json=$(curl_https "${RELEASE_BASE_URL}/${1}/manifest.json")
    manifest_sha256=$(parse_platform_checksum "$manifest_json" "$PLATFORM")
    if ! validate_sha256 "$manifest_sha256"; then
        fail "invalid or missing SHA-256 checksum for platform '${PLATFORM}' in manifest for ${1}"
    fi
    normalize_sha256 "$manifest_sha256"
}

installed_version() {
    if [ -x "${INSTALL_DIR}/claude" ]; then
        raw_version=$("${INSTALL_DIR}/claude" --version 2>/dev/null || true)
        parse_version_token "$raw_version"
    fi
}

requested_version="${CLAUDE_VERSION:-}"
requested_url="${CLAUDE_URL:-}"
requested_sha256="${CLAUDE_SHA256:-}"

if [ -n "$requested_sha256" ]; then
    if ! validate_sha256 "$requested_sha256"; then
        fail "CLAUDE_SHA256 must be a 64-character hexadecimal SHA-256 digest"
    fi
    requested_sha256=$(normalize_sha256 "$requested_sha256")
fi

if [ -n "$requested_url" ]; then
    case "$requested_url" in
        https://*) ;;
        *) fail "CLAUDE_URL must use https://" ;;
    esac
fi

if [ -z "$requested_version" ] || [ "$requested_version" = "latest" ] || [ "$requested_version" = "stable" ]; then
    if [ -n "$requested_url" ] || [ -n "$requested_sha256" ]; then
        fail "CLAUDE_VERSION must be set to a specific version when CLAUDE_URL or CLAUDE_SHA256 is provided"
    fi
    channel="${requested_version:-latest}"
    target_version=$(fetch_channel_version "$channel")
    download_url="${RELEASE_BASE_URL}/${target_version}/${PLATFORM}/claude"
    expected_sha256=""
else
    if ! validate_version "$requested_version"; then
        fail "invalid CLAUDE_VERSION: $requested_version"
    fi
    target_version="$requested_version"

    if [ -n "$requested_url" ]; then
        if [ -z "$requested_sha256" ]; then
            fail "CLAUDE_SHA256 is required when CLAUDE_URL is set"
        fi
        download_url="$requested_url"
        expected_sha256="$requested_sha256"
    else
        download_url="${RELEASE_BASE_URL}/${target_version}/${PLATFORM}/claude"
        expected_sha256="$requested_sha256"
    fi
fi

current_version=$(installed_version)
if [ "$current_version" = "$target_version" ]; then
    printf 'install-claude: Claude Code %s is already installed\n' "$target_version"
    exit 0
fi

if [ -z "$expected_sha256" ]; then
    expected_sha256=$(fetch_manifest_checksum "$target_version")
fi

staging_dir=$(mktemp -d "${INSTALL_DIR}/.install-claude.XXXXXX")
trap 'rm -rf "$staging_dir"' EXIT

staged_bin="${staging_dir}/claude"
curl_https "$download_url" --output "$staged_bin"
printf '%s  %s\n' "$expected_sha256" "$staged_bin" | sha256sum -c - >/dev/null

chmod 0555 "$staged_bin"

actual_version=$(parse_version_token "$("$staged_bin" --version)")
if [ "$actual_version" != "$target_version" ]; then
    fail "downloaded binary reported version '${actual_version}', expected '${target_version}'"
fi

mv -f "$staged_bin" "${INSTALL_DIR}/claude"

test "$(installed_version)" = "$target_version"
printf 'install-claude: installed Claude Code %s\n' "$target_version"
