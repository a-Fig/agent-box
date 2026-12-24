#!/bin/sh
# Gives Incus's HTTPS API and web UI a real certificate (Let's Encrypt, through Tailscale) for this
# node's tailnet name, so browsers and clients trust https://<name>:8443 without a warning.
# Needs HTTPS certificates enabled for the tailnet (admin console, DNS). A weekly systemd timer
# reruns it; Tailscale renews when under a third of the 90 days is left, and Incus restarts only
# when the certificate changed. Restarting the Incus daemon leaves running boxes alone.
#
# A host whose clients connected while it had its self-signed certificate keeps that one: they pinned
# it, and a new one would cut them all off (#581).
set -eu
exec </dev/null
name=$(tailscale status --json --peers=false | python3 -c 'import json, sys; print(json.load(sys.stdin)["Self"]["DNSName"].rstrip("."))')
[ -n "$name" ] || { echo "tailscale has no DNS name for this node; is it joined?" >&2; exit 1; }
dir=/var/lib/agent-box/cert
# With a .selfsigned copy, Incus already serves a tailnet certificate, perhaps for this node's old
# name. Nobody pins that one, so it is replaced.
if [ ! -f "$dir/$name.crt" ] && [ ! -f /var/lib/incus/server.crt.selfsigned ]; then
  clients=$(incus query '/1.0/certificates?recursion=1' | python3 -c 'import json, sys; print(sum(c.get("type") == "client" for c in json.load(sys.stdin)))')
  if [ "$clients" -gt 0 ]; then
    echo "kept Incus's self-signed certificate: $clients connected client(s) pin it"
    exit 0
  fi
fi
mkdir -p "$dir"
tailscale cert --cert-file "$dir/$name.crt" --key-file "$dir/$name.key" "$name"
if cmp -s "$dir/$name.crt" /var/lib/incus/server.crt; then
  echo "certificate for $name unchanged"
  exit 0
fi
[ -f /var/lib/incus/server.crt.selfsigned ] || cp -p /var/lib/incus/server.crt /var/lib/incus/server.crt.selfsigned
[ -f /var/lib/incus/server.key.selfsigned ] || cp -p /var/lib/incus/server.key /var/lib/incus/server.key.selfsigned
install -m 0644 "$dir/$name.crt" /var/lib/incus/server.crt
install -m 0600 "$dir/$name.key" /var/lib/incus/server.key
systemctl restart incus
echo "installed a new certificate for $name and restarted Incus"
