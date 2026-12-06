package main

import (
	"context"
	"errors"
	"fmt"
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

// serviceInstall writes the command ($1) and the unit ($2) and starts the
// unit. A box just launched may still be booting, so it waits for systemd.
const serviceInstall = `set -e
for _ in $(seq 60); do
  case $(systemctl is-system-running 2>/dev/null || true) in running|degraded) break;; esac
  sleep 1
done
printf '%s\n' "$1" > /etc/box-service.sh
printf '%s' "$2" > /etc/systemd/system/box-service.service
systemctl daemon-reload
systemctl enable --now box-service.service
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
		return errors.New("a service box can't have the GPU: one GPU box runs at a time, and My PC stops it")
	}
	extra := []string{"-c", jobrun.ServiceKey + "=true"}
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
	if _, err := a.incusOK(ctx, "config", "set", a.target(name), expiresKey+"="); err != nil {
		return fmt.Errorf("%w%s", err, left)
	}
	fmt.Fprintf(a.Out, "service box %s runs: %s\n", name, displayCommand(cmd))
	if port == 0 {
		return nil
	}
	return a.Expose(ctx, name, port)
}
