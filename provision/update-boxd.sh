#!/usr/bin/env bash
# update-boxd.sh [TAG]: install a released boxd in the agents distro, as root.
# agent-box-update.timer runs it hourly with no TAG: it takes the release the
# host's update channel chooses (#329), off, stable or nightly, set on the
# dashboard and kept in the agents project (user.agent-box.updates and
# user.agent-box.update-hold). The installed boxd chooses it
# (boxd -update-target). With a TAG it installs that release, a prerelease or
# an older one included, as a move made by hand (docs/releasing.md).
#
# It downloads the release's boxd, unit and install-boxd.sh, checks them
# against the release's SHA256SUMS, runs the new boxd with -version and
# refuses it unless it says the tag, then hands the three files to that
# install-boxd.sh, which keeps the running boxd as boxd.old, health-checks
# the new one and rolls back.
#
# A boxd that isn't a release (deploy-boxd.sh's builds from a checkout) is
# left alone by the timer, as a dev build never updates itself in Murmur.
# AGENT_BOX_NO_UPDATE=1, in the environment or in /etc/agent-box/update.env,
# turns the timer off; a TAG given by hand still installs.
set -euo pipefail

REPO=${AGENT_BOX_REPO:-a-Fig/agent-box}
BOXD=/opt/agent-box/bin/boxd
TAG=${1:-}

say() { printf 'update-boxd: %s\n' "$*"; }
fail() { printf 'update-boxd: %s\n' "$*" >&2; exit 1; }
is_tag() { printf '%s' "$1" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'; }

[ "$(id -u)" = 0 ] || fail "run as root"
if [ -z "$TAG" ] && [ "${AGENT_BOX_NO_UPDATE:-0}" != 0 ]; then
  say "AGENT_BOX_NO_UPDATE is set: not updating"
  exit 0
fi

cur=
if [ -x "$BOXD" ]; then
  cur=$("$BOXD" -version 2>/dev/null | awk '{ print $2 }') || cur=
  cur=${cur:-unknown} # a boxd from before -version: a dev build
fi

if [ -z "$TAG" ]; then
  if [ -z "$cur" ]; then
    say "no boxd installed (setup installs one, with its config): not updating"
    exit 0
  fi
  if ! is_tag "$cur"; then
    say "boxd is a dev build ($cur), not a release: not updating (update-boxd.sh TAG installs one)"
    exit 0
  fi
  # Unread, the choice isn't taken for stable: Off would install, and a held nightly come back.
  channel=$(incus project get agents user.agent-box.updates </dev/null) || fail "can't read the host's update choice"
  hold=$(incus project get agents user.agent-box.update-hold </dev/null) || fail "can't read the host's update choice"
  if [ "$channel" = off ]; then
    exit 0 # off on the dashboard: quiet, as an up-to-date hour is
  fi
  TAG=$("$BOXD" -update-target -channel "$channel" -hold "$hold") || fail "boxd couldn't choose a release"
  [ -n "$TAG" ] || exit 0 # nothing newer on the channel: quiet
fi
is_tag "$TAG" || fail "$TAG is not a release tag like v1.2.3"
if [ "$cur" = "$TAG" ]; then
  say "boxd is already $TAG"
  exit 0
fi

exec 9>/run/agent-box-update.lock
flock -n 9 || fail "another update is running"
DIR=$(mktemp -d /opt/agent-box-update.XXXXXX)
trap 'rm -rf "$DIR"' EXIT
cd "$DIR"
say "downloading $TAG (boxd now: ${cur:-none})"
base="https://github.com/$REPO/releases/download/$TAG"
for f in SHA256SUMS boxd-linux-amd64 agent-box-boxd.service install-boxd.sh; do
  curl -fsSL -m 300 -o "$f" "$base/$f" || fail "downloading $f from $TAG failed"
done
sums=$(grep -E '  (boxd-linux-amd64|agent-box-boxd\.service|install-boxd\.sh)$' SHA256SUMS || true)
[ "$(printf '%s\n' "$sums" | grep -c .)" = 3 ] || fail "$TAG's SHA256SUMS doesn't list boxd-linux-amd64, agent-box-boxd.service and install-boxd.sh"
printf '%s\n' "$sums" | sha256sum --quiet -c - || fail "checksum mismatch in $TAG: nothing was changed"
chmod 0755 boxd-linux-amd64
says=$(./boxd-linux-amd64 -version 2>/dev/null | awk '{ print $2 }') || says=
[ "$says" = "$TAG" ] || fail "$TAG's boxd says it is \"$says\", not $TAG: nothing was changed"

# install-boxd.sh's own folder layout: boxd, the unit and their sums.
mkdir install
mv boxd-linux-amd64 install/boxd
mv agent-box-boxd.service install-boxd.sh install/
(cd install && sha256sum boxd agent-box-boxd.service install-boxd.sh > SHA256SUMS)
say "installing boxd $TAG"
bash install/install-boxd.sh
say "boxd is $TAG"
