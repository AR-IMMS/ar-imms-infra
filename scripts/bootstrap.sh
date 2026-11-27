#!/usr/bin/env bash

set -euo pipefail

STEP_VERSION="0.31.0"

# Install missing system dependencies.
for tool in openssl jq curl; do
    if ! command -v "$tool" >/dev/null 2>&1; then
        sudo apt-get install -y "$tool"
    fi
done

# Install the pinned Smallstep CLI version if missing.
if ! command -v step >/dev/null 2>&1; then
    echo "Installing Smallstep CLI ${STEP_VERSION}..."

    case "$(uname -m)" in
        x86_64)  arch="amd64" ;;
        aarch64) arch="arm64" ;;
        *) echo "Unsupported architecture"; exit 1 ;;
    esac

    tmp_dir=$(mktemp -d)
    trap 'rm -rf "$tmp_dir"' EXIT

    package="step-cli_${STEP_VERSION}-1_${arch}.deb"
    base_url="https://github.com/smallstep/cli/releases/download/v${STEP_VERSION}"

    curl -fsSL "$base_url/$package" \
        -o "$tmp_dir/$package"

    curl -fsSL "$base_url/checksums.txt" \
        -o "$tmp_dir/checksums.txt"

    # Verify the downloaded package before installation.
    (
        cd "$tmp_dir"
        awk -v file="$package" '$2 == file' checksums.txt |
            sha256sum --check --strict
    )

    sudo dpkg -i "$tmp_dir/$package"
fi

# Verify installed versions.
step_version=$(step version)
openssl_version=$(openssl version)

[[ $step_version =~ ^Smallstep\ CLI/0\.31\.0([[:space:]]|$) ]] || {
    echo "Unexpected Smallstep version: $step_version"
    exit 1
}

[[ $openssl_version =~ ^OpenSSL\ [34]\. ]] || {
    echo "Unexpected OpenSSL version: $openssl_version"
    exit 1
}

echo "PASS: All required PKI tools are available."