# provision

Setup scripts for the host that runs the boxes: a Linux server, or a Windows gaming PC through WSL2. Read `../docs/DESIGN.md` first. Nothing here touches disks, partitions or boot config. Every script is safe to re-run.

A machine needs no checkout for them: `box` carries the ones that set up a host, and `box setup files <folder>` writes them there (in releases after v0.2.0; older ones need `git clone`). `embed.go` lists them, and its test fails when `setup-host.sh` or `install-pc.ps1` uses a file that isn't in it. `deploy-boxd.sh` still runs from a checkout.

## A Linux server

`box setup` does this section for the owner, from the scripts it carries, and turns the host off again (#580). What follows is the same by hand; `setup-host.sh --off` stops the boxes and Incus, at boot too, and `--on` starts it again as it was. Off masks Incus's units, because its package turns them on again at every upgrade. On a host that joined a tailnet, `box setup run` adds the dashboard and the queue; by hand that is `setup-host.sh --dashboard` with a `boxd` beside it. A host whose clients connected before keeps Incus's self-signed certificate, because they pinned it (#581). A firewall such as `ufw` must allow port 8443 in, and `incusbr0` traffic, or boxes get no network.

Ubuntu or Debian with Linux 6.12 or newer (Incus 7.x's minimum; Ubuntu 24.04 gets it from `linux-generic-hwe-24.04`, Debian 13 ships it), systemd, and no Incus or one whose `default` pool is btrfs and whose `incusbr0` is a managed bridge. As root, from a checkout (or with the folder `box setup files` wrote in place of `provision`):

```sh
sudo bash provision/setup-host.sh --build-base
# with the dashboard and queue, which need a Linux build of boxd beside the script
# (boxd-linux-amd64 from a release, or cmd/boxd built for Linux), saved as provision/boxd;
# without it that step is skipped (sudo drops other variables):
# TS_AUTHKEY=tskey-auth-... sudo --preserve-env=TS_AUTHKEY bash provision/setup-host.sh --tailscale --build-base
```

It ends by printing the line a client runs, such as `echo <fingerprint> | incus remote add pc https://<host>:8443 --token <token> --project agents`. The echo answers the client's check of the host's self-signed certificate with its fingerprint, so it is checked without a prompt; the token is single-use. Once a client is trusted, a rerun makes no new token without `--new-client`. `--remote NAME` names the remote (default `pc`; `box` finds one with another name through `hosts.json`), and `--host ADDR` sets the address in it (default the tailnet name with `--tailscale`, else the address of the default route).

With no tray, the mode is Shared for good; a box runs on its size's CPUs in every mode. Caps are sized from the machine unless set: `limits.cpu` `nproc` (at least 4), `limits.memory` 3/4 of RAM (set once), `limits.instances` that divided by 2GiB (at most 10), `limits.disk` 18GiB a box plus the 30GiB cache, and a btrfs pool of 80% of the free disk under `/var/lib` (at most 200GiB). The pool must be at least 60GiB, the cache and one medium box, so a host needs 75GiB free; with 6GiB of RAM the memory cap is 4GiB, one medium box. `AGENTS_CPU_CAP`, `AGENTS_MEM_CAP`, `AGENTS_MAX_BOXES`, `AGENTS_DISK_CAP` and `AGENTS_POOL_SIZE` override them, and `AGENTS_CACHE_SIZE` the cache volume (the pool's floor is that plus 30GiB). Docker on the same machine would cut boxes off the network with its firewall rules; `agent-box-docker-forward.service` lets their traffic through each time Docker starts. GPU boxes need WSL, so they don't start here. Incus listens on `:8443` on every interface, guarded by client certificates.

## A machine lent as an overflow host

`install-pc.ps1 -Overflow` sets up a Windows machine its owner also uses: a distro that is off
until a run wakes it, with `.wslconfig` and WSL itself left alone and no keep-alive task or tray.
It needs `-BoxdPath` and `-BoxwakePath`; `-PoolGB` and `-CacheGB` size its disk, which the
installer measures on the Windows drive.
`../docs/overflow.md` has the steps and what it leaves on the machine.

## A Windows gaming PC: order

Windows refuses to run scripts until it is told otherwise: `Set-ExecutionPolicy -Scope Process RemoteSigned` allows them in that window only.

1. **`bootstrap-ssh.ps1`** (Admin PowerShell on the PC, once). Gives the laptop SSH over the tailnet.
   ```powershell
   .\bootstrap-ssh.ps1 -PublicKey 'ssh-ed25519 AAAA... laptop'
   ```
   Do it from the PC's own console, or from a session that arrives over the tailnet. LAN SSH stops working afterwards.
2. **`install-pc.ps1`** (Admin PowerShell, copy this whole folder to the PC first).
   ```powershell
   $env:TS_AUTHKEY = 'tskey-auth-...'    # optional; or -TailscaleAuthKey
   .\install-pc.ps1 -AcceptVmp [-InstallDir D:\agent-box\wsl\agents] [-BoxtrayPath C:\...\boxtray.exe] [-BuildBase]
   ```
   If Windows features had to be enabled, it asks for a reboot; run it again afterwards.
3. **`setup-host.sh --tailscale`** runs by itself at the end of step 2 (inside the distro, as root). To run it again by hand: `wsl -d agents -u root --exec bash /opt/agent-box-provision/setup-host.sh [--build-base|--rebuild-base]`; a host already on the tailnet keeps its Tailscale steps without the flag. On WSL it keeps the PC's caps and the GPU keys. On an existing host whose `agent-base` predates `#194`, ordinary reruns keep the legacy `default` profile's cloud-init intact until `--rebuild-base` publishes the new image.
4. Add the agents' client cert (setup prints its `incus remote add` line), then `incus remote add pc https://agent-box.<tailnet>.ts.net:8443 --token ...` on the laptop. Use the tailnet name, not an IP: Incus serves a Let's Encrypt certificate for that name (`https-cert.sh`, needs HTTPS certificates enabled in the tailnet's DNS settings, before the first client connects: after that Incus keeps the self-signed one that client pinned), so the client trusts it without pinning and renewals need no client change.

## Updating boxd

`deploy-boxd.sh`, run from the laptop, builds boxd from the checkout and installs it with `systemd/agent-box-boxd.service` in one go, so the PC's binary and unit come from one commit, and stamps boxd with it (the dashboard's foot shows boxd's and the tray's commits):

```bash
provision/deploy-boxd.sh user@pc-host      # or AGENT_BOX_PC=user@pc-host; boxd is built on a box
```

It sends one tar over SSH and pipes it into the distro with a `.cmd` (the distro has no `/mnt/c`, and cmd keeps a binary stdin intact where PowerShell doesn't). In the distro, `install-boxd.sh` checks the SHA-256 sums and changes nothing on a mismatch. One install runs at a time. A running boxd that is healthy is kept as `boxd.old`, with its unit as `agent-box-boxd.service.old`; an unhealthy one isn't, so a retry never replaces the last good build. Then it restarts the service. After 8 seconds the service must be active, must not have restarted itself, must answer HTTP, and boxd must have logged no WARNING (such as a missing `INCUS_CONF`). If any of that fails, or the script is cut off after swapping files, it puts the old ones back, restarts them, and fails. It was written after the PC's unit was found older than this folder's (2026-11-25), and tried on the PC that day: a deploy, a checksum mismatch, and a rollback from a boxd that exits at once.

Released builds update themselves (docs/releasing.md). `agent-box-update.timer` runs `update-boxd.sh` 2 minutes after the distro starts, then hourly: it takes GitHub's latest stable release when it is newer than the installed boxd, checks the release's `SHA256SUMS`, refuses a boxd whose `-version` doesn't say the tag, and installs through that release's `install-boxd.sh`. It never moves to an older release, and leaves alone a boxd that isn't one, such as `deploy-boxd.sh`'s. `AGENT_BOX_NO_UPDATE=1` in `/etc/agent-box/update.env` turns it off. To put a boxd on releases, or install a prerelease or an older one by hand, run `agent-box-update-boxd <tag>` as root in the distro.

Files: `default-profile.yaml` (project `agents`'s `default` profile: limits, nesting, cache volume), `agent-base.yaml` (build-only cloud-init passed during `--build-base` / `--rebuild-base`, disabled in the published image), `incus-preseed.yaml` (Incus init), `wsl.conf` (copied to `/etc/wsl.conf`).

### Switching the expiry timer to host job state

Setup, checkout deploys and release updates install the wrapper used by the existing
`agent-box-reaper.timer`. Run `/usr/local/sbin/agent-box-reaper --dry-run` as root in
the distro to verify the installed path. Update both the interactive tray and the
headless enforcer to a build that leaves expiry to the timer.

The wrapper uses timestamp expiry on hosts with an older or missing boxd. This keeps
idle boxes expiring during setup and rollback. Timestamp expiry leaves protected boxes
in place until a capable boxd returns and can reconcile them. Drain older jobs carrying
the 24-hour deadline before relying on timestamp expiry.

## What changes on the PC, and how to undo it

| Script | Change | Undo |
|---|---|---|
| `bootstrap-ssh.ps1` | OpenSSH Server capability; `sshd` Automatic + running | `Stop-Service sshd; Set-Service sshd -StartupType Disabled; Remove-WindowsCapability -Online -Name OpenSSH.Server~~~~0.0.1.0` |
| | line in `%ProgramData%\ssh\administrators_authorized_keys` | delete that line (or the file) |
| | firewall rule `agent-box SSH (tailnet only)`; stock rule `OpenSSH-Server-In-TCP` disabled | `Remove-NetFirewallRule -DisplayName 'agent-box SSH (tailnet only)'; Enable-NetFirewallRule -Name OpenSSH-Server-In-TCP` |
| | registry `HKLM:\SOFTWARE\OpenSSH\DefaultShell` | `Remove-ItemProperty HKLM:\SOFTWARE\OpenSSH -Name DefaultShell` |
| | `standby-timeout-ac` = 0 | `powercfg /change standby-timeout-ac 30` (or your old value) |
| `install-pc.ps1` | Windows features WSL and Virtual Machine Platform, only if they were off. VMP can cost a few percent in games and some anti-cheats object. | `Disable-WindowsOptionalFeature -Online -FeatureName VirtualMachinePlatform` (and `Microsoft-Windows-Subsystem-Linux`), then reboot. Do not do this while other WSL distros matter to you. |
| | `%USERPROFILE%\.wslconfig`: `[wsl2] memory, swap, vmIdleTimeout`, `[experimental] autoMemoryReclaim, sparseVhd`. Other keys are kept; first backup is `.wslconfig.agent-box.bak`. | restore the backup, or delete those five keys; `wsl --shutdown` |
| | WSL distro `agents` (one VHDX under `-InstallDir`, default `<biggest drive>\agent-box\wsl\agents`) | `wsl --unregister agents` (deletes the distro and all boxes), then delete the folder |
| | `/etc/wsl.conf` in the distro | goes with the distro |
| | Scheduled Task `agent-box-wsl-keepalive` | `Unregister-ScheduledTask agent-box-wsl-keepalive -Confirm:$false` |
| | Scheduled Task `agent-box-tray` (only with `-BoxtrayPath`) | `Unregister-ScheduledTask agent-box-tray -Confirm:$false` |
| | Scheduled Task `agent-box-enforcer` (only with `-BoxtrayPath`) | `Unregister-ScheduledTask agent-box-enforcer -Confirm:$false` |
| | `%TEMP%\agent-box-dl` (rootfs download) | delete it |
| `setup-host.sh` | Zabbly apt repo + key, `incus`, `incus-ui-canonical`, Tailscale (all inside the distro) | `apt remove` them; `rm /etc/apt/sources.list.d/zabbly-incus-stable.sources` |
| | Incus: storage pool `default`, bridge `incusbr0`, HTTPS `:8443`, project `agents` (restricted, caps, `cache` volume), its `default` profile, image `agent-base` | `incus project delete agents` after removing its instances and volume; or just `wsl --unregister agents` |
| | Incus network ACL `agent-box-no-tailnet` on `incusbr0`, which keeps boxes off the tailnet (`block-tailnet.sh`; a `boxd` update sets it too) | `incus network unset incusbr0 security.acls`, then `incus network acl delete agent-box-no-tailnet` |
| | Tailscale node `agent-box` | `tailscale logout` in the distro and remove the node in the admin console |
| | With `-BoxdPath`: `boxd` in `/opt/agent-box/bin`, `agent-box-boxd.service`, `/etc/agent-box/boxd.json` (owners: this node's tailnet login), and `tailscale serve` on 443 to `127.0.0.1:7766` | `tailscale serve --https=443 off`, `systemctl disable --now agent-box-boxd`, delete those files |
| | `/usr/local/sbin/agent-box-update-boxd` (`update-boxd.sh`), `agent-box-update.service` and `.timer` | `systemctl disable --now agent-box-update.timer`, then delete the three |
| `deploy-boxd.sh` | `boxd` and `boxd.old` in `/opt/agent-box/bin`; `agent-box-boxd.service` and its `.old` in `/etc/systemd/system`; `/run/agent-box-deploy.lock` | as for `-BoxdPath` above |

## Details

- **Secrets.** The Tailscale auth key travels only through the environment (`WSLENV`) and `tailscale up --authkey`. It's never written to disk by these scripts. Client-cert tokens are printed by `setup-host.sh` and don't expire unless `core.remote_token_expiry` is set. It makes one only while no restricted client is trusted for `agents`, or with `--new-client`; `incus config trust revoke-token <name>` drops an unused one.
- **Re-running** `install-pc.ps1` skips what exists: features, distro, `.wslconfig` keys, `/etc/wsl.conf`, tasks (re-registered with `-Force`). `setup-host.sh` installs a `boxd` that `-BoxdPath` staged in this run, never over a newer installed one (by mtime), and deletes the staged copy once the step succeeds; `deploy-boxd.sh` updates boxd after setup. With any boxd installed, it (re)applies `boxd.json`, `tailscale serve` and a missing unit. It skips the preseed when the `default` pool exists and re-applies project caps (all but `limits.memory`, which the tray owns), the `restricted.*` keys and the profile every time. `features.profiles` and `features.images` can't change after a project exists: if `agents` has the wrong ones, the script stops and prints how to recreate the project.
- **Modes and limits.** Setup sets `limits.instances=10` (`AGENTS_MAX_BOXES`), `limits.cpu=32` (`AGENTS_CPU_CAP`) and `limits.disk=320GiB` (`AGENTS_DISK_CAP`), and `limits.memory=12GiB` (`AGENTS_MEM_CAP`) only on a new project. From then on the tray sets `limits.memory` and `limits.cpu` by mode (32GiB and 32 CPUs in Full, 12GiB and 12 otherwise, never below what boxes hold), puts each box's `limits.cpu` back to its size's, and re-enforces them every tick. A mode check in `box` is advisory; the tray's per-tick enforcement is what holds the limits. Per-box `limits.memory` is set by size at launch (1/2/4/8GiB). The VM ceiling is installed RAM minus 6 GB (`-MemoryGB`, 26 on the PC) with 24GB of swap (`-SwapGB`), which the tray uses to hand frozen boxes' RAM back to Windows. Why these numbers: `../docs/DESIGN.md` (Box sizes, Memory).
- **Kernel.** Incus 7.x needs Linux 6.12+. `install-pc.ps1` runs `wsl --update`; `setup-host.sh` fails if `uname -r` is older (then `wsl --shutdown` and re-run). Changing `.wslconfig` applies after `wsl --shutdown`, which stops every WSL distro.
- **The tray has no client cert.** It runs `incus` as root inside the distro (`wsl.exe -d agents -u root --exec incus`), which talks to Incus over the local socket as admin. So anything that can run `wsl.exe` as the PC's Windows user can change the modes, and agents, with their restricted cert over the network, can't.
- **VMs.** `setup-host.sh` reports whether `/dev/kvm` exists. If not, `nestedVirtualization=true` under `[wsl2]` in `.wslconfig` is the usual fix on Windows 11.

## Boxes are compute, not storage

Boxes are throwaway. Nothing on one is kept: push work to git before the box goes.

- **Expiry.** `box` stamps every box with `user.expires` (RFC3339 UTC): a reserved date in year 9999 while a job runs, so nothing reaps it (24h from now from a `box` older than that), and 2h after the job finishes (so an idle box lives 2h). A job whose exit box never reads (no push, no `box_job`) would keep that, so boxd, which sees every job end, sets the same 2h (30 minutes for a throwaway, as box gives it) once nothing else runs there, in a write Incus refuses if the box changed since boxd read it, and only over the job's own expiry (#53). A throwaway's room can then be taken for a launch; `box job` gives its end from boxd's history once the box is gone (#90).
- **Reaper.** `agent-box-reaper.timer` runs `/usr/local/sbin/agent-box-reaper` (`provision/reaper.sh`)
  inside the distro in every mode, freeing RAM and disk. When `boxd` supports `-reap`, it applies
  host job-state protection (protecting active jobs, services, and `user.box.hold-until`); during
  setup or rollback it falls back to timestamp-based `user.expires` deletion. Instances with a
  missing or malformed `user.expires` are skipped, and failed deletes retry on the next run.
- **Disk caps.** Root disk 18/30/40GiB per box by size, set by `box` at launch. `default-profile.yaml` gives other launches the 30GiB default. The 320GiB project cap includes the shared 30GiB cache volume. Rerunning setup applies the lower cache quota in place on Btrfs. If usage is already over 30GiB, free space before applying the quota so writes can continue. This WSL ext4 configuration lacks the project quotas needed by an Incus `dir` pool.
- **Only `/cache` survives**, and it is a cache: it can be wiped at any time (Go, npm, Gradle, uv and browser downloads rebuild it).
