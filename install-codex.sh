#!/bin/sh
set -eu

GITHUB_REPO='openai/codex'
RELEASE_API_BASE="https://api.github.com/repos/${GITHUB_REPO}/releases"
DOWNLOAD_PREFIX="https://github.com/${GITHUB_REPO}/releases/download/"
ASSET_NAME='codex-x86_64-unknown-linux-musl.tar.gz'
ARCHIVE_MEMBER='codex-x86_64-unknown-linux-musl'
INSTALL_DIR="${CODEX_INSTALL_DIR:-/opt/codex}"

fail() {
    printf 'install-codex: %s\n' "$1" >&2
    exit 1
}

curl_https() {
    curl --fail --silent --show-error --location \
        --proto '=https' --proto-redir '=https' \
        --connect-timeout 15 --retry 3 --max-time 300 "$@"
}

curl_github_api() {
    if [ -n "${GITHUB_TOKEN:-}" ]; then
        curl_https \
            -H 'Accept: application/vnd.github+json' \
            -H "Authorization: Bearer ${GITHUB_TOKEN}" \
            "$@"
    else
        curl_https \
            -H 'Accept: application/vnd.github+json' \
            "$@"
    fi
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
    # codex --version outputs e.g. "codex-cli 0.177.4"
    printf '%s\n' "$1" | awk 'NR == 1 { print $NF }'
}

extract_release_field() {
    # $1 = release JSON, $2 = asset name, $3 = field ("tag" | "url" | "sha256")
    # Uses only basic regexes (no [[:space:]]) for mawk/Debian compatibility and
    # handles both compact and pretty-printed GitHub API JSON.
    printf '%s\n' "$1" | tr '\r\n\t' '   ' | awk -v asset="$2" -v field="$3" '
        {
            if (field == "tag") {
                if (match($0, /"tag_name"[ ]*:[ ]*"[^"]*"/)) {
                    s = substr($0, RSTART, RLENGTH)
                    sub(/^"tag_name"[ ]*:[ ]*"/, "", s)
                    sub(/"$/, "", s)
                    print s
                    exit
                }
                next
            }
            sub(/^.*"assets"[ ]*:[ ]*\[/, "")
            gsub(/}[ ]*,[ ]*{/, "\n")
            n = split($0, chunks, "\n")
            for (i = 1; i <= n; i++) {
                c = chunks[i]
                if (!match(c, /"name"[ ]*:[ ]*"[^"]*"/)) {
                    continue
                }
                name = substr(c, RSTART, RLENGTH)
                sub(/^"name"[ ]*:[ ]*"/, "", name)
                sub(/"$/, "", name)
                if (name != asset) {
                    continue
                }
                if (field == "url" && match(c, /"browser_download_url"[ ]*:[ ]*"[^"]*"/)) {
                    s = substr(c, RSTART, RLENGTH)
                    sub(/^"browser_download_url"[ ]*:[ ]*"/, "", s)
                    sub(/"$/, "", s)
                    print s
                    exit
                }
                if (field == "sha256" && match(c, /"digest"[ ]*:[ ]*"sha256:[0-9a-fA-F]+"/)) {
                    s = substr(c, RSTART, RLENGTH)
                    sub(/^"digest"[ ]*:[ ]*"sha256:/, "", s)
                    sub(/"$/, "", s)
                    print s
                    exit
                }
            }
        }
    '
}

fetch_release_metadata() {
    release_json=$(curl_github_api "$1")
    release_tag=$(extract_release_field "$release_json" "$ASSET_NAME" "tag")
    release_url=$(extract_release_field "$release_json" "$ASSET_NAME" "url")
    release_sha256=$(extract_release_field "$release_json" "$ASSET_NAME" "sha256")

    case "$release_tag" in
        rust-v*)
            release_version="${release_tag#rust-v}"
            ;;
        *)
            fail "unexpected release tag '${release_tag}' from GitHub API"
            ;;
    esac
    if ! validate_version "$release_version"; then
        fail "invalid version '${release_version}' in GitHub release"
    fi
    case "$release_url" in
        "${DOWNLOAD_PREFIX}"*) ;;
        *) fail "unexpected download URL in GitHub release" ;;
    esac
    if ! validate_sha256 "$release_sha256"; then
        fail "invalid or missing SHA-256 digest for ${ASSET_NAME} in GitHub release"
    fi
    release_sha256=$(normalize_sha256 "$release_sha256")
}

installed_version() {
    if [ -x "${INSTALL_DIR}/codex" ]; then
        raw_version=$("${INSTALL_DIR}/codex" --version 2>/dev/null || true)
        parse_version_token "$raw_version"
    fi
}

requested_version="${CODEX_VERSION:-}"
requested_url="${CODEX_URL:-}"
requested_sha256="${CODEX_SHA256:-}"

if [ -n "$requested_sha256" ]; then
    if ! validate_sha256 "$requested_sha256"; then
        fail "CODEX_SHA256 must be a 64-character hexadecimal SHA-256 digest"
    fi
    requested_sha256=$(normalize_sha256 "$requested_sha256")
fi

if [ -n "$requested_url" ]; then
    case "$requested_url" in
        https://*) ;;
        *) fail "CODEX_URL must use https://" ;;
    esac
fi

if [ -z "$requested_version" ] || [ "$requested_version" = "latest" ]; then
    if [ -n "$requested_url" ] || [ -n "$requested_sha256" ]; then
        fail "CODEX_VERSION must be set to a specific version when CODEX_URL or CODEX_SHA256 is provided"
    fi
    fetch_release_metadata "${RELEASE_API_BASE}/latest"
    target_version="$release_version"
    download_url="$release_url"
    expected_sha256="$release_sha256"
else
    case "$requested_version" in
        rust-v*)
            target_version="${requested_version#rust-v}"
            ;;
        *)
            target_version="$requested_version"
            ;;
    esac
    if ! validate_version "$target_version"; then
        fail "invalid CODEX_VERSION: $requested_version"
    fi

    current_version=$(installed_version)
    if [ "$current_version" = "$target_version" ]; then
        printf 'install-codex: Codex CLI %s is already installed\n' "$target_version"
        exit 0
    fi

    if [ -n "$requested_url" ]; then
        if [ -z "$requested_sha256" ]; then
            fail "CODEX_SHA256 is required when CODEX_URL is set"
        fi
        download_url="$requested_url"
        expected_sha256="$requested_sha256"
    elif [ -n "$requested_sha256" ]; then
        download_url="${DOWNLOAD_PREFIX}rust-v${target_version}/${ASSET_NAME}"
        expected_sha256="$requested_sha256"
    else
        fetch_release_metadata "${RELEASE_API_BASE}/tags/rust-v${target_version}"
        if [ "$release_version" != "$target_version" ]; then
            fail "GitHub release tag '${release_tag}' did not match requested version '${target_version}'"
        fi
        download_url="$release_url"
        expected_sha256="$release_sha256"
    fi
fi

current_version=$(installed_version)
if [ "$current_version" = "$target_version" ]; then
    printf 'install-codex: Codex CLI %s is already installed\n' "$target_version"
    exit 0
fi

staging_dir=$(mktemp -d "${INSTALL_DIR}/.install-codex.XXXXXX")
trap 'rm -rf "$staging_dir"' EXIT

archive="${staging_dir}/codex.tar.gz"
curl_https "$download_url" --output "$archive"
printf '%s  %s\n' "$expected_sha256" "$archive" | sha256sum -c - >/dev/null

tar -xzf "$archive" -C "$staging_dir" "$ARCHIVE_MEMBER"
staged_bin="${staging_dir}/${ARCHIVE_MEMBER}"
chmod 0555 "$staged_bin"

actual_version=$(parse_version_token "$("$staged_bin" --version)")
if [ "$actual_version" != "$target_version" ]; then
    fail "downloaded binary reported version '${actual_version}', expected '${target_version}'"
fi

mv -f "$staged_bin" "${INSTALL_DIR}/codex"

test "$(installed_version)" = "$target_version"
printf 'install-codex: installed Codex CLI %s\n' "$target_version"
