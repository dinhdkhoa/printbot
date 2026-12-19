# printbot

Lightweight Telegram-to-IPP print bot for home/household network printers loaded with plain A4 paper (tested with Brother HL-L2360DW over IPP/PWG-raster). Designed to run inside an unprivileged Debian LXC container on Proxmox VE.

## Features

- **1/4-A4 Label mode & Full A4 mode**: auto-crops whitespace around shipping/return labels (e.g. Shopee labels), renders at 100% scale with dashed cut lines onto a plain A4 sheet, or prints Full A4 documents.
- **Direct IPP printing**: talks directly to the printer over IPP (`application/pdf` or `image/pwg-raster` via `pdftoppm`) without CUPS or vendor drivers.
- **Printer resilience**: retries transient busy/unreachable printer states for up to 2 minutes, reports clear hardware errors (paper out, cover open, offline, toner-low warning), and provides an inline **Retry** button.
- **Self-updating**: group admins can run `/update` in Telegram, or run `update` inside the container, with SHA-256 checksum verification, candidate `selftest`, atomic binary swap (`.old` backup), and automatic `systemd` restart.

## Quick Start (Proxmox VE)

Run this one-liner in the Proxmox host shell (`root`):

```bash
bash -c "$(curl -fsSL https://raw.githubusercontent.com/dinhdkhoa/printbot/main/install/install.sh)"
```

The installer provides `whiptail` menus for:

- **Install (Default)**: next free CTID, hostname `printbot`, `vmbr0`, DHCP, 1 core, 256 MB RAM, 2 GB disk, unprivileged Debian stable LXC with `onboot=1`, `poppler-utils`, and `unattended-upgrades`.
- **Install (Advanced)**: custom CTID, hostname, storage, bridge, DHCP or static IP (e.g. `192.168.2.x/24` + gateway), DNS, cores, RAM, and disk.
- **Update existing container**: upgrades `/opt/printbot/printbot` inside an existing LXC via `/usr/local/bin/update` without touching `/etc/printbot/config.toml` or `/etc/printbot/secrets.env`.

### Telegram Bot Setup (`@BotFather`)

Before running the installer:

1. Message `@BotFather` and run `/newbot` to obtain your bot token.
2. **Disable privacy mode** so the bot can read `/print` commands and files/photos in your group:
   - Send `/setprivacy` to `@BotFather`
   - Select your bot
   - Choose **Disable**
3. During installation, the installer validates your token (`getMe`), probes your printer via IPP `Get-Printer-Attributes`, and asks you to add the bot to your Telegram group and send `/print` so it can auto-detect `group_id` (with a manual numeric ID fallback).

## Telegram Commands

- `/print` — Send with a PDF/image caption or reply `/print` to a message/album to preview and print (**¼ Label** or **Full A4**).
- `/help` — Show the usage guide and inline button reference.
- `/update` — Check GitHub Releases for a newer version and update the service (group admins only).

## Container Paths & Updates

- Binary: `/opt/printbot/printbot` (symlinked at `/usr/local/bin/printbot`, owned by `printbot:printbot` so Telegram `/update` can swap without root)
- Config: `/etc/printbot/config.toml`
- Secrets: `/etc/printbot/secrets.env` (`0600`, `printbot:printbot`)
- State directory: `/var/lib/printbot`
- Systemd unit: `/etc/systemd/system/printbot.service`
- Container update helper: `/usr/local/bin/update`

To update manually inside the container:

```bash
update
```

## Local Build & Test

Requires Go (see `go.mod`) and `poppler-utils` (`pdftoppm`) for PWG-raster tests:

```bash
go build -o printbot ./cmd/printbot
go vet ./...
go test -race ./...
```

To lint and syntax-check the installer and updater scripts:

```bash
bash -n install/install.sh install/update.sh
shellcheck install/install.sh install/update.sh
```

CLI usage:

```text
printbot <run|selftest|version> [--config path] [--secrets path]
```
