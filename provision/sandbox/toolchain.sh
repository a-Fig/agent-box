#!/bin/bash
# Installs a box's toolchain on Ubuntu 24.04, as root, for a cloud host whose image is built from a
# script (Daytona, E2B). It follows provision/agent-base.yaml without Docker, gh and the shared /cache, as the
# Modal runner's image does.
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
GO_VERSION=1.27.5 # go.mod's; toolchain_test.go holds them together
NODE_MAJOR=22     # .github/workflows/test.yml's
arch=$(dpkg --print-architecture)

apt-get update -qq
apt-get install -y -qq git build-essential curl ca-certificates unzip jq tar gzip gnupg python3 \
  openjdk-17-jdk-headless
# Chromium's runtime libraries, for Puppeteer and Playwright suites (browser_pkgs in agent-base.yaml).
apt-get install -y -qq --no-install-recommends \
  libatk1.0-0t64 libatk-bridge2.0-0t64 libcups2t64 libdrm2 libxkbcommon0 libxcomposite1 \
  libxdamage1 libxfixes3 libxrandr2 libgbm1 libpango-1.0-0 libcairo2 libasound2t64 libnss3 \
  libnspr4 libxshmfence1 libgtk-3-0t64 fonts-liberation

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
go_url="https://dl.google.com/go/go${GO_VERSION}.linux-${arch}.tar.gz"
curl -fsSL "$go_url" -o "$tmp/go.tgz"
echo "$(curl -fsSL "$go_url.sha256")  $tmp/go.tgz" | sha256sum -c - >/dev/null
rm -rf /usr/local/go
tar -C /usr/local -xzf "$tmp/go.tgz"
# Jobs run in a login shell, where /etc/profile resets PATH (#630).
ln -sf /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/

curl -fsSL "https://deb.nodesource.com/setup_${NODE_MAJOR}.x" | bash -
apt-get install -y -qq nodejs
curl -LsSf https://astral.sh/uv/install.sh | env UV_INSTALL_DIR=/usr/local/bin UV_NO_MODIFY_PATH=1 sh

rm -rf /var/lib/apt/lists/*
go version && node --version && uv --version
