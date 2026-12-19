# printbot

Lightweight Telegram-to-IPP print service in Go for household/small-office printers loaded with plain A4 paper (built for a **Brother HL-L2360DW** over IPP/PWG-raster). Runs inside an unprivileged Debian LXC container on Proxmox VE with zero CUPS or vendor drivers.

## How It Works

- **¼-A4 Label mode:** Detects non-white content bounds, crops whitespace, auto-rotates 90° if that fits better, preserves **100% scale** when it fits a quarter of A4 (`105 × 148.5 mm`, shrinking only if oversized, never enlarging), places single labels top-left with dashed cut lines, and packs albums up to 4 per sheet (`TL → TR → BL → BR`).
- **Full A4 mode:** Prints PDFs as-is and auto-fits/rotates images (`JPG`, `PNG`, `WebP`) onto A4, with inline buttons for **Copies (`1`/`2`/`3`)** and **Double-sided (`On`/`Off`)**.
- **Exact PNG preview before printing:** Every `/print` sends a preview image (and stitches multi-sheet batches into one preview). Nothing prints until you tap **🖨 Print**.
- **Direct IPP & resilience:** Queries `Get-Printer-Attributes` (`application/pdf` or 600 dpi monochrome `image/pwg-raster` via `pdftoppm`), retries sleeping/unreachable printers for up to 2 minutes, reports clear hardware errors (paper out, cover/door open) with a **🔄 Retry** button, and warns on low toner.
- **Self-updating:** Group admins can run `/update` in Telegram, or run `update` inside the container, with `SHA256SUMS` verification, candidate `selftest`, `.old` backup, and `systemd` restart.

> **Out of scope (v1):** Host-based/GDI printers (e.g., HP LaserJet P1102w), Office/HTML/HEIC files, web UI, job history/database, and reusing partially printed sheets.

---

## Setup Guide

### 1. Prerequisites

1. **Printer on the network:**
   - Assign a static DHCP lease to your Brother printer (e.g., `192.168.2.165`) on the same subnet/VLAN as your Proxmox bridge (`vmbr0`).
   - Ensure IPP (TCP port `631`) is enabled on the printer.

2. **Create the Telegram bot with `@BotFather`:**
   - Send `/newbot` to `@BotFather` and copy the bot token (`TELEGRAM_BOT_TOKEN`).
   - **Disable privacy mode** (required so the bot sees `/print` captions on albums and `/print` replies):
     1. Send `/setprivacy` to `@BotFather`
     2. Choose your bot
     3. Select **Disable**
   - Add the bot to your target Telegram group. *(If the bot was already in the group before disabling privacy mode, remove it from the group and add it back.)*
   - Make anyone who should be allowed to run `/update` a **group administrator**.

3. **Ensure a GitHub Release exists (for first-time LXC download):**
   - If you forked or are deploying from your own repo before the first tag exists, push a `v*` tag so GitHub Actions builds `printbot-linux-amd64`, `printbot-linux-arm64`, and `SHA256SUMS`:
     ```bash
     git tag v0.1.0
     git push origin v0.1.0
     ```

---

### 2. Install on Proxmox VE (One-Line Installer)

Run this as `root` in the **Proxmox host shell**:

```bash
bash -c "$(curl -fsSL https://raw.githubusercontent.com/dinhdkhoa/printbot/main/install/install.sh)"
```

The `whiptail` wizard offers three actions:

- **Install (Default):** Next free CTID, hostname `printbot`, `vmbr0`, DHCP, 1 core, 256 MB RAM, 2 GB disk, unprivileged current Debian stable LXC with `onboot=1`, `poppler-utils`, and `unattended-upgrades`.
- **Install (Advanced):** Custom CTID, hostname, rootfs/template storage, bridge, DHCP or static IPv4 CIDR + gateway (e.g. `192.168.2.50/24` / `192.168.2.1`), DNS server, cores, RAM, and disk size.
- **Update existing container:** Runs `/usr/local/bin/update` inside an existing `printbot` LXC while preserving config and secrets.

During installation, the script validates inputs **before** creating the container:

1. **BotFather token:** Verified against Telegram `getMe`.
2. **Printer IP / URL:** Verified via binary IPP `Get-Printer-Attributes` on port `631` (default suggestion `192.168.2.165` → `ipp://192.168.2.165/ipp/print`). Fails fast if unreachable.
3. **Telegram Group ID:** Polls `getUpdates` for 60 seconds while you send `/print` in the group, with a manual numeric ID fallback (e.g., `-1001234567890`).

Once provisioned, the installer writes config/secrets, runs `printbot selftest` as the `printbot` user, and starts `printbot.service`.

---

### 3. Manual Configuration Reference

If configuring or adjusting files manually inside the container:

`/etc/printbot/config.toml`:

```toml
printer_url = "ipp://192.168.2.165/ipp/print"
group_id    = -1001234567890
pending_ttl = "1h"
print_retry = "2m"
github_repo = "dinhdkhoa/printbot"
state_dir   = "/var/lib/printbot"
```

`/etc/printbot/secrets.env` (`chmod 0600`, owned by `printbot:printbot`):

```env
TELEGRAM_BOT_TOKEN=123456789:ABCDEF...
```

CLI usage:

```text
printbot <run|selftest|version> [--config path] [--secrets path]
```

(`PRINTBOT_CONFIG` and `PRINTBOT_SECRETS` environment variables override the default `/etc/printbot/*` paths when flags are omitted.)

---

## Using the Bot in Telegram

The bot only listens to the configured `group_id` and stays silent on normal chat messages, direct messages, and other groups.

### Commands

| Command | Who | Usage |
|---|---|---|
| `/print` | Any group member | Send as the caption on a PDF/image/album, or reply `/print` to an earlier file, photo, or album |
| `/help` | Any group member | Show the quick usage guide and button summary |
| `/update` | Group admins only | Check GitHub Releases, verify checksum, self-test, swap binary, and restart |

### Printing Workflows

- **Single file or photo:** Attach a PDF, JPG, PNG, or WebP with `/print` as the caption—or reply `/print` to one already in chat.
- **Album (up to 10 items):** Select multiple files/photos in Telegram ("Group items") with `/print` in the caption, or reply `/print` to any item of a recent album (cached in memory for `pending_ttl`, 1 hour by default).
  - In **¼ Label** mode, items pack 4 per sheet across as many A4 pages as needed (e.g., 6 labels → 2 sheets of 4 + 2).
  - In **Full A4** mode, items print in order as a single job.
- **Tip for barcodes:** Send shipping/return labels **as a File** rather than a compressed Photo. Low-resolution compressed photos automatically show: `⚠️ Sent as photo — barcode may blur. Resend as File for best quality.`
- **Inline buttons:**
  - `¼ Label` / `Full A4` — Switch layout mode and regenerate the preview.
  - `1` / `2` / `3` & `Double-sided: Off/On` — Shown in `Full A4` mode.
  - `🖨 Print` — Sends the job to the printer (previews expire after `1h`).
  - `🔄 Retry` — Shown if printing failed (e.g., out of paper or cover open).

---

## Operations & Maintenance

### Container Paths

- Binary: `/opt/printbot/printbot` (symlinked at `/usr/local/bin/printbot`, directory owned by `printbot:printbot` so Telegram `/update` can swap binaries without root)
- Config: `/etc/printbot/config.toml`
- Secrets: `/etc/printbot/secrets.env` (`0600`, `printbot:printbot`)
- State directory: `/var/lib/printbot` (stores transient post-restart update marker)
- Systemd unit: `/etc/systemd/system/printbot.service`
- Update helper: `/usr/local/bin/update`

### Common Commands (Inside LXC)

```bash
# Service status and logs
systemctl status printbot
journalctl -u printbot -f

# Run connectivity self-test (config + Telegram getMe + IPP Get-Printer-Attributes)
runuser -u printbot -- /opt/printbot/printbot selftest \
  --config /etc/printbot/config.toml \
  --secrets /etc/printbot/secrets.env

# Update binary manually (preserves config & secrets)
update

# Roll back to previous binary if ever needed
mv /opt/printbot/printbot.old /opt/printbot/printbot
chown printbot:printbot /opt/printbot/printbot
systemctl restart printbot
```

---

## Troubleshooting

- **Bot does not react to `/print` on albums or replies:** Confirm `/setprivacy` is set to **Disable** in `@BotFather`, remove the bot from the group, and add it back. Also verify `group_id` in `/etc/printbot/config.toml`.
- **Printer check fails or jobs time out:** Verify the printer's static IP (`192.168.2.165`) responds on port `631` from the Proxmox host/LXC and has paper/closed covers.
- **Return label barcode won't scan:** Resend the label using Telegram's **File** attachment option instead of a compressed gallery photo, and verify the preview shows the full label unclipped.

---

## Local Development & Release

Requires Go (`1.24+`, see [go.mod](go.mod)) and `poppler-utils` (`pdftoppm`), plus `shellcheck` for script linting:

```bash
CGO_ENABLED=0 go build -o printbot ./cmd/printbot
go vet ./...
go test -race ./...

bash -n install/install.sh install/update.sh
shellcheck install/install.sh install/update.sh
```

Pushing a version tag (`v*`) triggers [release.yml](.github/workflows/release.yml) to run `go test -race ./...`, cross-compile static `printbot-linux-amd64` and `printbot-linux-arm64` binaries, generate `SHA256SUMS`, and publish a GitHub Release.
