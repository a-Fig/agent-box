package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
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

// managerAskTimeout bounds the one question setup asks the host it is pointed at.
const managerAskTimeout = 5 * time.Second

// managerKind says what kind of machine the manager-to-be at base is, so the owner hears it
// before anything is written when that machine sleeps (#528). A good manager is always on:
// while it is down, cloud launches stop and box status loses the other hosts' last state.
// warn is true when the machine is known to sleep. What box knows without asking comes first,
// since it holds while the host is off and in a dry run: hosts.json's overflow hosts, and this
// machine's own name. Then the host's own boxd is asked, once; a dry run asks nothing.
func (a *App) managerKind(ctx context.Context, base string, dryRun bool) (line string, warn bool) {
	u, _ := url.Parse(base)
	overflowText := "WARNING: " + u.Hostname() + " is an overflow host: its runtime is off until a run wakes it, and shuts down minutes after its last job. As the manager it would be down most of the time."
	// An overflow host is off most of the time, and then can't be asked. Its dashboard is at
	// its runtime's address and its waker at the machine's own: either names a sleeper.
	hosts, _ := a.configuredHosts()
	for _, h := range hosts {
		if !h.overflow() && h.Wake == "" {
			continue
		}
		for _, addr := range []string{h.DashboardURL, h.Wake} {
			if hu, err := url.Parse(addr); err == nil && addr != "" && strings.EqualFold(hu.Hostname(), u.Hostname()) {
				return overflowText, true
			}
		}
	}
	// A machine's tailnet name is usually its hostname's first label: box running on the
	// manager-to-be is, as a rule, box on a laptop or a desk PC, the machines that sleep.
	here, _ := os.Hostname()
	if here, _, _ = strings.Cut(here, "."); here != "" && strings.EqualFold(strings.SplitN(u.Hostname(), ".", 2)[0], here) {
		return "WARNING: " + u.Hostname() + " is the machine this command runs on. If it is one you work on, it sleeps, restarts for updates or leaves the house, and takes the manager down with it.", true
	}
	if dryRun {
		return "dry run: " + u.Hostname() + " isn't asked what kind of machine it is; without --dry-run, setup asks its boxd and warns if it sleeps.", false
	}
	ctx, cancel := context.WithTimeout(ctx, managerAskTimeout)
	defer cancel()
	code, body, err := a.boxdRequest(ctx, http.MethodGet, base+"/api/state", "", nil)
	var st dash.State
	if err != nil || code != http.StatusOK || json.Unmarshal(body, &st) != nil || len(st.Machines) == 0 {
		return "Couldn't ask " + u.Hostname() + " what kind of machine it is (is its boxd up, and this device on its tailnet?). If it ever sleeps or is switched off, choose another.", false
	}
	switch m := st.Machines[0]; {
	case m.Config.Overflow:
		return overflowText, true
	case m.Tray != nil || m.Enforcer != "" || m.TrayLastSeen != nil:
		// A tray has reported in: only a Windows PC has one.
		return "WARNING: " + u.Hostname() + " is a Windows PC its owner uses. It is down whenever that PC is off, asleep or restarting, whatever mode it is in.", true
	case m.NoTray:
		return u.Hostname() + " is a server with no tray: a good manager for as long as it stays on.", false
	}
	// A boxd from before it said whether a tray can run there (v0.2.0), or one whose tray has
	// never reported: it could be either.
	return u.Hostname() + " doesn't say whether it is a server or a PC someone uses. If it ever sleeps or is switched off, choose another.", false
}

const managerSleepsText = `  Cloud launches stop and box status loses the other hosts' last state while it
  is down. Better: box setup cloudflare (never sleeps, $0), or an always-on
  machine at home. Setup goes on; run it again with another --url to change it.
`

func (a *App) setupManager(ctx context.Context, o managerSetup) error {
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
	// The tokens controller.json names are the ones the hosts and the old manager have.
	clientTokenFile := filepath.Join(dir, "controller-client-token")
	if cfg, _, err := configuredController(); err == nil && cfg != nil {
		clientTokenFile = cfg.TokenFile
	}
	hostTokenFile := hostTokenPath(clientTokenFile)
	out := a.Out
	fmt.Fprint(out, managerCostText)
	fmt.Fprintln(out)
	line, warn := a.managerKind(ctx, base, o.DryRun)
	fmt.Fprintln(out, line)
	if warn {
		fmt.Fprint(out, managerSleepsText)
	}
	fmt.Fprintln(out)

	// A manager this one replaces is recorded, so box setup carry can copy what it holds
	// once this one answers (setup_carry.go).
	oldURL, oldPrev, err := readControllerMove(controllerPath)
	if err != nil {
		return err
	}
	previous := previousManager(oldURL, oldPrev, base)
	before, after, err := mergeControllerConfig(controllerPath, base, clientTokenFile, previous)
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
			fmt.Fprintln(out, "1. keep the tokens already in", filepath.Dir(clientTokenFile))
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
  1. Copy them to /etc/agent-box/ as controller-host-token and
     controller-client-token, readable only by root (chmod 600).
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
	if previous != "" {
		fmt.Fprintf(out, `
The manager until now was %s. Leave it running, and once
the new one answers (step 3) run: box setup carry
It copies the cloud pause, tier list, hosts turned off and host notes from the
old manager and lists the hosts that don't push to the new one yet. Until it has
run, cloud launches stop, and a PC that was turned off takes runs.
`, previous)
	}
	return nil
}
