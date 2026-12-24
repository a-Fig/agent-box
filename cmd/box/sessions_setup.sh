#!/bin/bash
# Sets up the sessions box (docs/sessions.md). `box sessions up` runs this in the box as root;
# running it again updates T3 Code, Claude Code and box, and keeps threads, files and logins.
#
# Its input, in the environment: BOX_VERSION (a release tag, or empty when up pushed a binary to
# /root/box), T3_CHANNEL (stable or nightly), BOX_REMOTE, GIT_NAME, GIT_EMAIL. Secrets come as
# files up pushed under $P, never here.
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
P=/var/lib/box-sessions # this box only: logins, T3's data
H=/home/ubuntu          # shared with the machines
PORT=3773

say() { printf '  %s\n' "$*"; }
quiet() { "$@" >/root/setup.log 2>&1 || { cat /root/setup.log >&2; exit 1; }; }
as_ubuntu() {
  setpriv --reuid=ubuntu --regid=ubuntu --init-groups -- env -i HOME=$H USER=ubuntu LOGNAME=ubuntu \
    SHELL=/bin/bash LANG=C.UTF-8 XDG_RUNTIME_DIR="/run/user/$(id -u ubuntu)" \
    PATH=$H/.local/bin:/usr/local/bin:/usr/bin:/bin "$@"
}
cd /

chown ubuntu:ubuntu $H $P
chmod 700 $P
[ -e $H/.profile ] || as_ubuntu cp -rT /etc/skel $H # a new volume
# The tools keep their usual folders in the home, but what holds a login is a link to this box's
# private folder. On a machine the link leads nowhere (gh's leads to a copy of its login).
as_ubuntu bash -c "mkdir -p ~/.config ~/projects ~/worktrees ~/scratch $P/{t3/userdata,claude,gh,incus}"
as_ubuntu ln -sfn $P/t3 $H/.t3
as_ubuntu ln -sfn $P/claude $H/.claude
as_ubuntu ln -sfn $P/gh $H/.config/gh
as_ubuntu ln -sfn $P/incus $H/.config/incus
as_ubuntu ln -sfn $H/scratch $P/t3/scratch # threads without a project
chown -R ubuntu:ubuntu $P/incus $P/gh

# The host keeps boxes off its tailnet, its own address there included (docs/ports.md). Its Incus
# answers on the boxes' bridge too, so its tailnet name leads there, and its certificate still fits.
host=$(sed -nE 's#^ *addr: https://([^/:]+\.ts\.net)(:[0-9]+)?/?$#\1#p' $P/incus/config.yml)
if [ -n "$host" ]; then
  { grep -vF " $host" /etc/hosts || true; echo "$(ip -4 route show default | awk '{print $3; exit}') $host"; } > /root/hosts
  cat /root/hosts > /etc/hosts
fi

if ! command -v incus >/dev/null; then
  say "installing the Incus client"
  key=$(mktemp)
  curl -fsSL https://pkgs.zabbly.com/key.asc -o "$key"
  got=$(gpg --show-keys --with-colons "$key" 2>/dev/null | awk -F: '$1=="fpr"{print $10; exit}')
  [ "$got" = 4EFC590696CB15B87C73A3AD82CC8797C838DCFD ] || { echo "Zabbly's key isn't the one expected: $got" >&2; exit 1; }
  install -D -m 0644 "$key" /etc/apt/keyrings/zabbly.asc
  rm -f "$key"
  . /etc/os-release
  printf 'Enabled: yes\nTypes: deb\nURIs: https://pkgs.zabbly.com/incus/stable\nSuites: %s\nComponents: main\nArchitectures: %s\nSigned-By: /etc/apt/keyrings/zabbly.asc\n' \
    "$VERSION_CODENAME" "$(dpkg --print-architecture)" > /etc/apt/sources.list.d/zabbly-incus-stable.sources
  quiet apt-get update
  quiet apt-get install -y incus-client
fi

say "installing box, Claude Code and T3 Code ($T3_CHANNEL)"
as_ubuntu mkdir -p $H/.local/bin
if [ -f /root/box ]; then
  install -o ubuntu -g ubuntu -m 0755 /root/box $H/.local/bin/box.new
  mv $H/.local/bin/box.new $H/.local/bin/box
  rm -f /root/box
else
  curl -fsSL https://raw.githubusercontent.com/a-Fig/agent-box/main/install.sh | quiet as_ubuntu env BOX_VERSION="$BOX_VERSION" sh
fi
curl -fsSL https://claude.ai/install.sh | quiet as_ubuntu bash
curl -fsSL https://t3.codes/install.sh | quiet as_ubuntu env T3CODE_CHANNEL="$T3_CHANNEL" sh

# The agents' shell: box under the name bash (sessions_shell.go).
mkdir -p /usr/local/lib/box
ln -sfn $H/.local/bin/box /usr/local/lib/box/bash

if [ -f $P/gh-token ]; then
  say "signing in to GitHub"
  as_ubuntu gh auth login --hostname github.com --git-protocol https --insecure-storage --with-token < $P/gh-token
  rm -f $P/gh-token
  as_ubuntu gh auth setup-git
fi
[ -z "$GIT_NAME" ] || as_ubuntu git config --global user.name "$GIT_NAME"
[ -z "$GIT_EMAIL" ] || as_ubuntu git config --global user.email "$GIT_EMAIL"

# T3 Code: threads' worktrees go to the shared home, and agents get box's shell. service.env may
# hold the Claude token (box sessions login), so only the lines set here are replaced.
as_ubuntu node -e '
  const fs = require("fs"), f = process.argv[1]; let s = {};
  try { s = JSON.parse(fs.readFileSync(f, "utf8")) } catch (e) { if (e.code !== "ENOENT") throw e }
  s.worktreesDirectory ||= process.argv[2]; s.environmentName ||= "AgentBox";
  fs.writeFileSync(f, JSON.stringify(s, null, 2))' $P/t3/userdata/settings.json $H/worktrees
env=$P/t3/service.env
{ grep -vE '^(SHELL|T3CODE_HOST|T3CODE_PORT|BOX_REMOTE)=' $env 2>/dev/null || true
  printf 'SHELL=/usr/local/lib/box/bash\nT3CODE_HOST=0.0.0.0\nT3CODE_PORT=%s\nBOX_REMOTE=%s\n' $PORT "$BOX_REMOTE"
} > $env.new
chown ubuntu:ubuntu $env.new
chmod 600 $env.new
mv $env.new $env

# Machines nobody uses are stopped from here (SessionsTidy).
echo 'd /run/box-sessions 0700 ubuntu ubuntu' > /etc/tmpfiles.d/box-sessions.conf
systemd-tmpfiles --create box-sessions.conf
# The machines share this /tmp and leave its old files to this box.
printf 'd /tmp 1777 root root 10d\nx /tmp/systemd-private-%%b-*\nX /tmp/systemd-private-%%b-*/tmp\n' > /etc/tmpfiles.d/tmp.conf
cat > /etc/systemd/system/box-sessions-tidy.service <<EOF
[Service]
Type=oneshot
User=ubuntu
Environment=HOME=$H
ExecStart=$H/.local/bin/box sessions tidy
EOF
cat > /etc/systemd/system/box-sessions-tidy.timer <<'EOF'
[Timer]
OnActiveSec=30s
OnUnitActiveSec=30s
AccuracySec=1s
[Install]
WantedBy=timers.target
EOF
systemctl daemon-reload
systemctl enable -q --now box-sessions-tidy.timer

say "starting T3 Code"
as_ubuntu env BOX_REMOTE="$BOX_REMOTE" box join >/dev/null || say "box join failed; sessions won't have box's tools"
loginctl enable-linger ubuntu
for _ in $(seq 50); do [ -S "/run/user/$(id -u ubuntu)/bus" ] && break; sleep 0.1; done
quiet as_ubuntu t3 service install
as_ubuntu t3 service restart >/dev/null 2>&1 || true
for _ in $(seq 60); do
  curl -fs -o /dev/null http://127.0.0.1:$PORT/.well-known/t3/environment && exit 0
  sleep 1
done
echo "T3 Code didn't answer on port $PORT within a minute:" >&2
as_ubuntu t3 service status >&2 || true
exit 1
