package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/a-Fig/agent-box/internal/controller"
)

// box setup manager makes a host's boxd the fleet manager (#357,
// docs/controller-protocol.md, "Who serves it"). box runs on the laptop and
// can't write the host's /etc/agent-box, so, as box setup cloudflare does for
// hosts, it makes the tokens and writes the laptop's side, then prints what to
// copy to each host.

type managerSetup struct {
	URL    string
	DryRun bool
}

const managerCostText = `box setup manager: what this means
  - The fleet manager is the host whose boxd every host pushes its state to,
    and where box reads the pause on cloud launches. It costs nothing.
  - Choose a host that's always on. While it's off or asleep, box status can't
    show other hosts' last state, and cloud launches stop because box can't
    read the pause.
  - Only devices on your tailnet can reach it. box setup cloudflare puts the
    manager on Cloudflare instead: it never sleeps, and its dashboard opens
    from anywhere.
`

func (a *App) setupManager(o managerSetup) error {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(o.URL), "/"))
	// tailscale serve listens on 443 only, so a port (say the Incus remote's 8443) is a mistake.
	if o.URL == "" || err != nil || u.Scheme != "https" || u.Path != "" || u.Port() != "" || !controller.ValidControllerURL(u.String()) {
		return errors.New("--url must be the manager host's tailnet address, like https://<host>.<tailnet>.ts.net")
	}
	base := u.String()
	dir, err := agentBoxConfigDir()
	if err != nil {
		return err
	}
	controllerPath := filepath.Join(dir, "controller.json")
	clientTokenFile := filepath.Join(dir, "controller-client-token")
	hostTokenFile := filepath.Join(dir, "controller-host-token")
	out := a.Out
	fmt.Fprint(out, managerCostText)
	fmt.Fprintln(out)

	before, after, err := mergeControllerConfig(controllerPath, base, clientTokenFile)
	if err != nil {
		return err
	}
	// Tokens that exist are kept, so a re-run (a URL typo, or moving from box setup cloudflare)
	// doesn't lock out hosts that already have them.
	var missing []string
	for _, f := range []string{clientTokenFile, hostTokenFile} {
		if _, err := os.Stat(f); os.IsNotExist(err) {
			missing = append(missing, f)
		} else if err != nil {
			return err
		}
	}
	if o.DryRun {
		fmt.Fprintln(out, "dry run: nothing below runs.")
		if len(missing) > 0 {
			fmt.Fprintf(out, "1. make %s (32 random bytes each, mode 0600)\n", strings.Join(missing, " and "))
		} else {
			fmt.Fprintln(out, "1. keep the tokens already in", dir)
		}
		fmt.Fprintf(out, "2. update %s:\n", controllerPath)
		fmt.Fprint(out, lineDiff(before, after))
		fmt.Fprintln(out, "3. print these steps:")
	} else {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		for _, f := range missing {
			tok, err := randomToken()
			if err != nil {
				return err
			}
			if err := writeSecretFile(f, []byte(tok+"\n")); err != nil {
				return err
			}
		}
		if err := writeFileAtomic(controllerPath, after, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s:\n%s", controllerPath, lineDiff(before, after))
	}

	manager, _ := plainJSON(map[string]any{
		"manager": map[string]string{
			"host_token_file":   "/etc/agent-box/controller-host-token",
			"client_token_file": "/etc/agent-box/controller-client-token",
		},
		"controller": map[string]string{
			"url": "http://127.0.0.1:7766", "token_file": "/etc/agent-box/controller-host-token", "id": "<host-id>",
		},
	}, "  ")
	others, _ := plainJSON(map[string]any{"controller": map[string]string{
		"url": base, "token_file": "/etc/agent-box/controller-host-token", "id": "<host-id>",
	}}, "  ")
	fmt.Fprintf(out, `
The tokens are in %s and
%s (0600; they are never printed).
Until the manager host is set up, box can't read the cloud pause, so cloud
launches stop.
On the manager host (for the PC, inside its agents distro), as root:
  1. Copy both files to /etc/agent-box/, readable only by root (chmod 600).
  2. Merge this into /etc/agent-box/boxd.json, replacing any "controller"
     block, then systemctl restart agent-box-boxd. Its controller block
     publishes to itself over loopback (7766, or boxd.json's "listen" port).
%s
  3. Check from here: curl -s %s/v1/health answers {"ok":true,"protocol":1}.
On each other host: copy controller-host-token to /etc/agent-box/ (chmod 600),
merge this into boxd.json, replacing any "controller" block, and restart boxd:
%s
For each id, use the host's name in hosts.json (pc without hosts.json); a-z,
0-9 and -, up to 40 characters. If they differ, set "controller_id" on that host.
Running box setup manager again keeps these tokens; delete them first to make new ones.
`, hostTokenFile, clientTokenFile, indent(strings.TrimSpace(string(manager)), "     "), base, indent(strings.TrimSpace(string(others)), "     "))
	return nil
}
