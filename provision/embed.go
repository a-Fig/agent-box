// Package provision embeds the files that set up a host, so box setup files can write them where
// there is no checkout of this repository (#578).
package provision

import "embed"

// FS holds what setup-host.sh and install-pc.ps1 need beside them. The scripts that run from a
// checkout (deploy-boxd.sh and its packaging) and tests stay out.
//
//go:embed setup-host.sh install-pc.ps1 bootstrap-ssh.ps1
//go:embed incus-preseed.yaml default-profile.yaml agent-base.yaml wsl.conf
//go:embed reaper.sh update-boxd.sh https-cert.sh block-tailnet.sh systemd
var FS embed.FS
