#!/bin/sh
# Keeps boxes off the host's tailnet (#760). A box's traffic leaves as the host's own, so without
# this another device there takes what a box asks for as asked by the host's owner.
#
# It is an Incus network ACL on the bridge, so Incus puts it back whenever it starts. It covers what
# crosses from the bridge to the host: a box's DNS still works when the host's resolver is
# Tailscale's, because it is Incus on the host that asks that one.
#
# setup-host.sh runs this, and so does every boxd install and update (install-boxd.sh), which is how
# a host set up before it gets it. Running it again changes nothing.
set -eu
acl=agent-box-no-tailnet
export INCUS_PROJECT=default # where the bridge is

incus network acl show "$acl" </dev/null >/dev/null 2>&1 || incus network acl create "$acl" </dev/null
incus network acl edit "$acl" <<'YAML'
description: Boxes can't reach the host's tailnet (agent-box, provision/block-tailnet.sh)
egress:
  - action: reject
    destination: 100.64.0.0/10,fd7a:115c:a1e0::/48
    state: enabled
ingress: []
config: {}
YAML

acls=$(incus network get incusbr0 security.acls </dev/null)
case ",$acls," in
  *",$acl,"*) ;;
  # With an ACL on it, a bridge rejects everything no rule allows unless told otherwise.
  ,,) incus network set incusbr0 security.acls="$acl" security.acls.default.egress.action=allow \
        security.acls.default.ingress.action=allow </dev/null ;;
  # The owner's own ACLs, and what they chose for the rest, stay.
  *) incus network set incusbr0 security.acls="$acls,$acl" </dev/null ;;
esac
