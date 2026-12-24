package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
)

// serviceSetupTTL is the expiry a service box has while it is set up. It is
// removed once the service runs, so a setup that fails leaves a box the reaper
// deletes.
const serviceSetupTTL = 10 * time.Minute

// serviceUnit is the systemd unit that runs a service box's command and
// starts it again when it exits or the box starts. The command is in
// /etc/box-service.sh; a login shell runs it so it has the PATH a job has.
const serviceUnit = `[Unit]
Description=box service (box service add)
After=network-online.target docker.service
Wants=network-online.target

[Service]
ExecStart=/bin/bash -l /etc/box-service.sh
WorkingDirectory=/root
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
`

// serviceInstall writes the command ($1) and the unit ($2), starts the unit
// and checks the command stayed up. A box just launched may still be booting,
// so it waits for systemd.
const serviceInstall = `set -e
for _ in $(seq 60); do
  case $(systemctl is-system-running 2>/dev/null || true) in running|degraded) break;; esac
  sleep 1
done
printf '%s\n' "$1" > /etc/box-service.sh
printf '%s' "$2" > /etc/systemd/system/box-service.service
systemctl daemon-reload
systemctl enable --now box-service.service
# A command that can't even start (a typo, a missing program) fails at once
# and would be restarted for ever: say so now, while the box still expires.
sleep 3
if ! systemctl is-active -q box-service.service || [ "$(systemctl show box-service.service -p NRestarts --value)" != 0 ]; then
  echo "the command didn't stay up:" >&2
  journalctl -u box-service.service -n 15 --no-pager -o cat >&2 || true
  exit 1
fi
`

// ServiceAdd launches a service box (docs/services.md): a box with no expiry
// that runs cmd under systemd and, with a port, publishes it to the tailnet.
func (a *App) ServiceAdd(ctx context.Context, name, size, reason string, port int, cmd []string) error {
	if size == "" {
		size = "small"
	}
	sz, err := lookupSize(size)
	if err != nil {
		return err
	}
	if sz.GPU {
		return errors.New("a service box can't have the GPU: it would keep one of the few GPU boxes for good, and My PC stops it")
	}
	// The tray would freeze it mid-setup, which then waits out its timeouts (#463).
	if a.mode(ctx) == "mypc" {
		return errMyPC{a.Remote}
	}
	var extra []string
	if reason != "" {
		extra = append(extra, "-c", reasonKey+"="+reason)
	}
	if err := a.launch(ctx, name, serviceSetupTTL, false, sz, extra...); err != nil {
		return err
	}
	left := fmt.Sprintf("; box %s is deleted in %d minutes unless you box rm it first", name, int(serviceSetupTTL.Minutes()))
	if _, err := a.incusOK(ctx, "exec", a.target(name), "--", "bash", "-c", serviceInstall, "box-service", jobrun.ShellCommand(cmd), serviceUnit); err != nil {
		return fmt.Errorf("starting the service: %w%s", err, left)
	}
	// One write makes it a service: marked, without expiry, and asking for its
	// port. Until then it is an ordinary box that expires, which boxd doesn't
	// start, so a setup that dies anywhere leaves nothing behind.
	set := []string{"config", "set", a.target(name), jobrun.ServiceKey + "=true", expiresKey + "="}
	if port != 0 {
		set = append(set, jobrun.PortKey+"="+strconv.Itoa(port))
	}
	if _, err := a.incusOK(ctx, set...); err != nil {
		return fmt.Errorf("%w%s", err, left)
	}
	fmt.Fprintf(a.Out, "service box %s runs: %s\n", name, displayCommand(cmd))
	if port == 0 {
		return nil
	}
	if err := a.waitForPublication(ctx, name, port); err != nil {
		fmt.Fprintf(a.Err, "box: service created, port publication pending: %v\n", err)
	}
	return nil
}
