#!/usr/bin/env bash
set -euo pipefail

REPO="${PRINTBOT_REPO:-dinhdkhoa/printbot}"
RAW_BASE="${PRINTBOT_RAW_BASE:-https://raw.githubusercontent.com/${REPO}/main}"
RAW_BASE="${RAW_BASE%/}"
GITHUB_API_BASE="${PRINTBOT_GITHUB_API_BASE:-https://api.github.com}"
GITHUB_API_BASE="${GITHUB_API_BASE%/}"
TELEGRAM_API_BASE="${PRINTBOT_TELEGRAM_API_BASE:-https://api.telegram.org}"
TELEGRAM_API_BASE="${TELEGRAM_API_BASE%/}"

DEFAULT_HOSTNAME="printbot"
DEFAULT_BRIDGE="vmbr0"
DEFAULT_CORES="1"
DEFAULT_RAM_MB="256"
DEFAULT_DISK_GB="2"
DEFAULT_PRINTER="192.168.2.165"
WT_TITLE="printbot Proxmox LXC Installer"

log() {
	printf '[install] %s\n' "$*" >&2
}

die() {
	printf '[install] ERROR: %s\n' "$*" >&2
	exit 1
}

wt_msg() {
	local text="$1"
	whiptail --title "$WT_TITLE" --msgbox "$text" 14 70 1>&2
}

wt_yesno() {
	local text="$1"
	whiptail --title "$WT_TITLE" --yesno "$text" 14 70 1>&2
}

wt_input() {
	local prompt="$1"
	local default_val="${2:-}"
	whiptail --title "$WT_TITLE" --inputbox "$prompt" 12 70 "$default_val" 3>&1 1>&2 2>&3
}

wt_menu() {
	local prompt="$1"
	shift
	whiptail --title "$WT_TITLE" --menu "$prompt" 18 72 8 "$@" 3>&1 1>&2 2>&3
}

require_proxmox_host() {
	[[ "$(id -u)" -eq 0 ]] || die "please run as root on the Proxmox host"
	local cmd
	for cmd in pct pvesm pveam pvesh whiptail curl python3; do
		command -v "$cmd" >/dev/null 2>&1 || die "required command not found: ${cmd}"
	done
}

host_dpkg_arch() {
	local arch
	arch="$(dpkg --print-architecture 2>/dev/null || uname -m)"
	case "$arch" in
	x86_64 | amd64) printf 'amd64\n' ;;
	aarch64 | arm64) printf 'arm64\n' ;;
	*) printf '%s\n' "$arch" ;;
	esac
}

select_latest_debian_template() {
	local arch="${1:-$(host_dpkg_arch)}"
	local selected
	selected="$(awk -v arch="$arch" '$2 ~ ("^debian-[0-9]+-standard_.*_" arch "\\.tar\\.(zst|gz|xz)$") { print $2 }' | sort -V | tail -n1)"
	[[ -n "$selected" ]] || die "no Debian ${arch} standard LXC template found in pveam"
	printf '%s\n' "$selected"
}

next_free_ctid() {
	local ctid
	if ctid="$(pvesh get /cluster/nextid 2>/dev/null)" && [[ "$ctid" =~ ^[0-9]+$ ]]; then
		printf '%s\n' "$ctid"
		return 0
	fi
	ctid=100
	while pct status "$ctid" >/dev/null 2>&1 || qm status "$ctid" >/dev/null 2>&1; do
		ctid=$((ctid + 1))
	done
	printf '%s\n' "$ctid"
}

select_storage() {
	local content_type="$1"
	local mode="${2:-auto}"
	local lines=()
	local name status
	while IFS= read -r line; do
		[[ -n "$line" ]] || continue
		name="$(awk '{print $1}' <<<"$line")"
		status="$(awk '{print $3}' <<<"$line")"
		[[ "$status" == "active" ]] || continue
		lines+=("$name" "active (${content_type})")
	done < <(pvesm status -content "$content_type" 2>/dev/null | tail -n +2)

	local count=$((${#lines[@]} / 2))
	[[ "$count" -gt 0 ]] || die "no active Proxmox storage found for content '${content_type}'"

	if [[ "$mode" == "auto" && "$count" -eq 1 ]]; then
		printf '%s\n' "${lines[0]}"
		return 0
	fi

	wt_menu "Select storage for ${content_type}:" "${lines[@]}"
}

validate_telegram_token() {
	local token="$1"
	[[ -n "$token" ]] || {
		printf 'Bot token cannot be empty\n' >&2
		return 1
	}

	local resp
	resp="$(curl -fsS --max-time 15 "${TELEGRAM_API_BASE}/bot${token}/getMe" 2>/dev/null)" || {
		printf 'Telegram API request failed (check token and network connectivity)\n' >&2
		return 1
	}

	python3 -c '
import json, sys
data = json.load(sys.stdin)
if not data.get("ok") or not isinstance(data.get("result"), dict):
    sys.stderr.write("Telegram getMe returned ok=false\n")
    sys.exit(1)
username = str(data["result"].get("username") or "").strip()
if not username:
    sys.stderr.write("Telegram getMe response missing bot username\n")
    sys.exit(1)
print(username)
' <<<"$resp"
}

normalize_printer_uri() {
	local raw="$1"
	raw="${raw#"${raw%%[![:space:]]*}"}"
	raw="${raw%"${raw##*[![:space:]]}"}"
	[[ -n "$raw" ]] || {
		printf 'Printer IP or URL cannot be empty\n' >&2
		return 1
	}

	if [[ "$raw" != *"://"* ]]; then
		raw="ipp://${raw}"
	fi

	local scheme rest host path
	scheme="${raw%%://*}"
	scheme="$(printf '%s' "$scheme" | tr '[:upper:]' '[:lower:]')"
	rest="${raw#*://}"
	case "$scheme" in
	ipp | ipps | http | https) ;;
	*)
		printf 'Unsupported printer URL scheme: %s\n' "$scheme" >&2
		return 1
		;;
	esac

	if [[ "$rest" == */* ]]; then
		host="${rest%%/*}"
		path="/${rest#*/}"
	else
		host="$rest"
		path="/ipp/print"
	fi
	[[ -n "$host" ]] || {
		printf 'Printer host is required\n' >&2
		return 1
	}

	printf '%s://%s%s\n' "$scheme" "$host" "$path"
}

printer_uri_to_http_url() {
	local uri="$1"
	local scheme rest host path
	scheme="${uri%%://*}"
	rest="${uri#*://}"
	if [[ "$rest" == */* ]]; then
		host="${rest%%/*}"
		path="/${rest#*/}"
	else
		host="$rest"
		path="/ipp/print"
	fi

	case "$scheme" in
	ipp)
		scheme="http"
		if [[ "$host" != *:* ]]; then
			host="${host}:631"
		fi
		;;
	ipps)
		scheme="https"
		if [[ "$host" != *:* ]]; then
			host="${host}:443"
		fi
		;;
	http | https) ;;
	*)
		return 1
		;;
	esac

	printf '%s://%s%s\n' "$scheme" "$host" "$path"
}

ipp_write_u16() {
	local val="$1"
	local hi lo
	printf -v hi '%02x' "$(((val >> 8) & 255))"
	printf -v lo '%02x' "$((val & 255))"
	printf '%b' "\\x${hi}\\x${lo}"
}

ipp_write_attr() {
	local tag_hex="$1"
	local name="$2"
	local value="$3"
	printf '%b' "\\x${tag_hex}"
	ipp_write_u16 "${#name}"
	printf '%s' "$name"
	ipp_write_u16 "${#value}"
	printf '%s' "$value"
}

build_ipp_get_attributes_frame() {
	local printer_uri="$1"
	LC_ALL=C
	# IPP 1.1 header: version 1.1, Get-Printer-Attributes (0x000B), request-id 1
	printf '%b' '\x01\x01\x00\x0b\x00\x00\x00\x01'
	# Operation attributes tag
	printf '%b' '\x01'
	ipp_write_attr '47' 'attributes-charset' 'utf-8'
	ipp_write_attr '48' 'attributes-natural-language' 'en'
	ipp_write_attr '45' 'printer-uri' "$printer_uri"
	ipp_write_attr '42' 'requesting-user-name' 'printbot'
	# End of attributes tag
	printf '%b' '\x03'
}

verify_ipp_response() {
	local resp_file="$1"
	local size
	size="$(wc -c <"$resp_file" | tr -d '[:space:]')"
	if [[ "$size" -lt 8 ]]; then
		printf 'Invalid IPP response (expected at least 8 bytes, got %s)\n' "$size" >&2
		return 1
	fi

	local header_hex ver_hi status_hi status_lo
	header_hex="$(od -An -tx1 -v -N4 "$resp_file" | tr -s '[:space:]' ' ')"
	read -r ver_hi _ status_hi status_lo <<<"$header_hex"
	if [[ "$ver_hi" != "01" && "$ver_hi" != "02" ]]; then
		printf 'Unexpected IPP version byte: 0x%s\n' "$ver_hi" >&2
		return 1
	fi
	if [[ "$status_hi" != "00" ]]; then
		printf 'Printer returned IPP error status 0x%s%s\n' "$status_hi" "$status_lo" >&2
		return 1
	fi
	return 0
}

check_ipp_printer() {
	local input="$1"
	local ctid="${2:-}"
	local printer_uri http_url tmp_resp
	printer_uri="$(normalize_printer_uri "$input")" || return 1
	http_url="$(printer_uri_to_http_url "$printer_uri")" || return 1

	tmp_resp="$(mktemp)"
	# shellcheck disable=SC2064
	trap "rm -f -- '$tmp_resp'" RETURN

	local -a curl_cmd=(curl -fsS --max-time 10 -X POST -H "Content-Type: application/ipp" --data-binary @- "$http_url")
	if [[ -n "$ctid" ]]; then
		curl_cmd=(pct exec "$ctid" -- "${curl_cmd[@]}")
	fi

	build_ipp_get_attributes_frame "$printer_uri" | "${curl_cmd[@]}" >"$tmp_resp" 2>/dev/null || {
		printf 'Printer at %s (%s) did not respond to IPP Get-Printer-Attributes\n' "$printer_uri" "$http_url" >&2
		return 1
	}

	verify_ipp_response "$tmp_resp" || return 1
	printf '%s\n' "$printer_uri"
}

extract_group_id_from_updates() {
	python3 -c '
import json, re, sys
data = json.load(sys.stdin)
if not data.get("ok"):
    sys.exit(2)
results = data.get("result") or []
max_id = 0
found_id = None
cmd_re = re.compile(r"^/print(@[A-Za-z0-9_]+)?(\s|$)")
for upd in results:
    uid = upd.get("update_id") or 0
    if uid > max_id:
        max_id = uid
    msg = upd.get("message") or upd.get("edited_message") or {}
    chat = msg.get("chat") or {}
    ctype = chat.get("type")
    if ctype not in ("group", "supergroup"):
        continue
    text = (msg.get("text") or msg.get("caption") or "").strip()
    if cmd_re.match(text):
        found_id = chat.get("id")
if found_id is not None:
    print(f"FOUND {found_id}")
else:
    print(f"OFFSET {max_id + 1 if max_id else 0}")
'
}

poll_group_id() {
	local token="$1"
	local timeout_sec="${2:-60}"
	local poll_sleep="${3:-2}"
	local deadline=$(($(date +%s) + timeout_sec))
	local offset=0
	local resp parsed kind val

	while [[ "$(date +%s)" -le "$deadline" ]]; do
		resp="$(curl -fsS --max-time 15 "${TELEGRAM_API_BASE}/bot${token}/getUpdates?offset=${offset}&timeout=5" 2>/dev/null)" || {
			sleep "$poll_sleep"
			continue
		}
		parsed="$(extract_group_id_from_updates <<<"$resp" 2>/dev/null || true)"
		read -r kind val <<<"$parsed"
		if [[ "$kind" == "FOUND" && "$val" =~ ^-?[0-9]+$ ]]; then
			printf '%s\n' "$val"
			return 0
		fi
		if [[ "$kind" == "OFFSET" && "$val" =~ ^[0-9]+$ && "$val" -gt "$offset" ]]; then
			offset="$val"
		fi
		if [[ "$poll_sleep" -gt 0 ]]; then
			sleep "$poll_sleep"
		fi
	done

	printf 'Timed out waiting for /print in a Telegram group\n' >&2
	return 1
}

render_config_toml() {
	local printer_url="$1"
	local group_id="$2"
	cat <<EOF
printer_url = "${printer_url}"
group_id = ${group_id}
pending_ttl = "1h"
print_retry = "2m"
github_repo = "${REPO}"
state_dir = "/var/lib/printbot"
EOF
}

render_secrets_env() {
	local token="$1"
	printf 'TELEGRAM_BOT_TOKEN=%s\n' "$token"
}

push_or_fetch_asset() {
	local ctid="$1"
	local rel_path="$2"
	local dest_path="$3"
	local mode="$4"
	local local_dir=""
	if [[ "${#BASH_SOURCE[@]}" -gt 0 ]]; then
		local_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
	fi
	if [[ -n "$local_dir" && -f "${local_dir}/$(basename "$rel_path")" ]]; then
		pct push "$ctid" "${local_dir}/$(basename "$rel_path")" "$dest_path" --perms "$mode"
	else
		pct exec "$ctid" -- curl -fsSL -o "$dest_path" "${RAW_BASE}/${rel_path}"
		pct exec "$ctid" -- chmod "$mode" "$dest_path"
	fi
}

provision_container() {
	local ctid="$1"
	local hostname="$2"
	local rootfs_storage="$3"
	local template_storage="$4"
	local bridge="$5"
	local ip_mode="$6"
	local static_ip="$7"
	local gateway="$8"
	local dns_server="$9"
	local cores="${10}"
	local ram_mb="${11}"
	local disk_gb="${12}"

	log "Updating Proxmox template list..."
	pveam update >/dev/null

	local template_name
	template_name="$(pveam available --section system | select_latest_debian_template "$(host_dpkg_arch)")"
	log "Selected template: ${template_name}"

	if ! pveam list "$template_storage" | grep -qF "$template_name"; then
		log "Downloading ${template_name} to ${template_storage}..."
		pveam download "$template_storage" "$template_name"
	fi

	local net0
	if [[ "$ip_mode" == "static" ]]; then
		net0="name=eth0,bridge=${bridge},ip=${static_ip},gw=${gateway}"
	else
		net0="name=eth0,bridge=${bridge},ip=dhcp"
	fi

	local create_args=(
		"$ctid"
		"${template_storage}:vztmpl/${template_name}"
		--hostname "$hostname"
		--cores "$cores"
		--memory "$ram_mb"
		--swap 256
		--rootfs "${rootfs_storage}:${disk_gb}"
		--net0 "$net0"
		--unprivileged 1
		--features nesting=1
		--onboot 1
		--start 1
	)
	if [[ -n "$dns_server" ]]; then
		create_args+=(--nameserver "$dns_server")
	fi

	log "Creating unprivileged LXC container ${ctid} (${hostname})..."
	pct create "${create_args[@]}"

	log "Waiting for container network..."
	pct exec "$ctid" -- bash -s <<'EOF' || die "container ${ctid} failed to obtain network connectivity"
for _ in $(seq 1 30); do
	if getent hosts github.com >/dev/null 2>&1; then
		exit 0
	fi
	sleep 1
done
exit 1
EOF

	log "Installing packages and unattended-upgrades inside container ${ctid}..."
	pct exec "$ctid" -- bash -euo pipefail -s <<'EOF'
export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y --no-install-recommends curl ca-certificates poppler-utils unattended-upgrades
cat >/etc/apt/apt.conf.d/20auto-upgrades <<-'AUTOEOF'
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
AUTOEOF
id -u printbot >/dev/null 2>&1 || useradd --system --home-dir /var/lib/printbot --shell /usr/sbin/nologin --user-group printbot
mkdir -p /opt/printbot /etc/printbot /var/lib/printbot
chown printbot:printbot /opt/printbot /etc/printbot /var/lib/printbot
chmod 0755 /opt/printbot /var/lib/printbot
chmod 0750 /etc/printbot
EOF

	log "Installing systemd unit and /usr/local/bin/update..."
	push_or_fetch_asset "$ctid" "install/printbot.service" "/etc/systemd/system/printbot.service" "0644"
	push_or_fetch_asset "$ctid" "install/update.sh" "/usr/local/bin/update" "0755"
	pct exec "$ctid" -- systemctl daemon-reload

	log "Downloading and verifying latest printbot release binary..."
	pct exec "$ctid" -- env \
		"PRINTBOT_REPO=${REPO}" \
		"PRINTBOT_GITHUB_API_BASE=${GITHUB_API_BASE}" \
		bash -euo pipefail -s <<'EOF'
arch="$(uname -m)"
case "$arch" in
x86_64 | amd64) arch="amd64" ;;
aarch64 | arm64) arch="arm64" ;;
*) echo "Unsupported arch: $arch" >&2; exit 1 ;;
esac
asset="printbot-linux-${arch}"
rel_json="$(curl -fsSL -H "Accept: application/vnd.github+json" -H "User-Agent: printbot-installer" "${PRINTBOT_GITHUB_API_BASE}/repos/${PRINTBOT_REPO}/releases/latest")"
urls="$(printf "%s" "$rel_json" | grep -oE '"browser_download_url"[[:space:]]*:[[:space:]]*"[^"]+"' | sed -E 's/.*"([^"]+)"$/\1/')"
bin_url="$(printf "%s\n" "$urls" | grep -E "/${asset}$" | head -n1)"
sums_url="$(printf "%s\n" "$urls" | grep -E "/SHA256SUMS$" | head -n1)"
[[ -n "$bin_url" && -n "$sums_url" ]] || { echo "Release missing binary or SHA256SUMS" >&2; exit 1; }
tmp_dir="$(mktemp -d)"
trap 'rm -rf -- "$tmp_dir"' EXIT
curl -fsSL -o "${tmp_dir}/${asset}" "$bin_url"
curl -fsSL -o "${tmp_dir}/SHA256SUMS" "$sums_url"
grep -E "^[0-9a-fA-F]{64}[[:space:]]+(\*|\./)?${asset}$" "${tmp_dir}/SHA256SUMS" > "${tmp_dir}/SHA256SUMS.target"
(cd "$tmp_dir" && sha256sum -c SHA256SUMS.target)
install -o printbot -g printbot -m 0755 "${tmp_dir}/${asset}" /opt/printbot/printbot
ln -sf /opt/printbot/printbot /usr/local/bin/printbot
EOF
}

prompt_bot_token() {
	local token username err_msg
	while true; do
		token="$(wt_input "Enter your Telegram BotFather token:\n\n(Make sure BotFather /setprivacy is set to Disable so the bot can read /print in your group.)" "")" || die "setup cancelled by user"
		token="${token#"${token%%[![:space:]]*}"}"
		token="${token%"${token##*[![:space:]]}"}"
		if username="$(validate_telegram_token "$token" 2>&1)"; then
			printf '%s\t%s\n' "$token" "$username"
			return 0
		else
			err_msg="$username"
			wt_yesno "Telegram token validation failed:\n\n${err_msg}\n\nRetry?" || die "Telegram token validation failed: ${err_msg}"
		fi
	done
}

prompt_printer_url() {
	local input="$DEFAULT_PRINTER"
	local verified err_msg
	while true; do
		input="$(wt_input "Enter the printer IP address or IPP URL:\n\n(Examples: 192.168.2.165 or ipp://192.168.2.165/ipp/print)" "$input")" || die "setup cancelled by user"
		if verified="$(check_ipp_printer "$input" 2>&1)"; then
			printf '%s\n' "$verified"
			return 0
		else
			err_msg="$verified"
			wt_yesno "Printer check failed:\n\n${err_msg}\n\nRetry with a different IP/URL? (No aborts setup)" || die "$err_msg"
		fi
	done
}

prompt_group_id() {
	local token="$1"
	local bot_username="$2"
	local group_id=""

	while true; do
		if wt_yesno "Group ID Detection:\n\n1. Open @BotFather and confirm /setprivacy is set to Disable for @${bot_username}.\n2. Add @${bot_username} to a Telegram GROUP (not a 1-on-1 DM).\n3. Send /print inside that group.\n\nChoose Yes to auto-detect Group ID via Telegram, or No to enter the numeric Group ID manually."; then
			wt_msg "Press OK, then send /print inside your Telegram GROUP within 60 seconds.\n\n(Sending /print in a direct message to @${bot_username} is ignored.)"
			log "Waiting up to 60s for /print in a Telegram group..."
			if group_id="$(poll_group_id "$token" 60 2)"; then
				printf '%s\n' "$group_id"
				return 0
			fi
			wt_yesno "No /print command was detected in any group within 60 seconds.\n\nRetry auto-detection? (Choose No to enter Group ID manually)" && continue
		fi

		while true; do
			group_id="$(wt_input "Enter the numeric Telegram Group ID (e.g. -1001234567890):" "")" || die "setup cancelled by user"
			group_id="${group_id#"${group_id%%[![:space:]]*}"}"
			group_id="${group_id%"${group_id##*[![:space:]]}"}"
			if [[ "$group_id" =~ ^-?[0-9]+$ && "$group_id" != "0" ]]; then
				printf '%s\n' "$group_id"
				return 0
			fi
			wt_yesno "Invalid Group ID '${group_id}'. Must be a non-zero integer (usually negative, e.g. -1001234567890).\n\nRetry?" || die "invalid group ID"
		done
	done
}

finalize_container_config() {
	local ctid="$1"
	local printer_url="$2"
	local group_id="$3"
	local bot_token="$4"
	local bot_username="$5"

	local tmp_cfg tmp_sec
	tmp_cfg="$(mktemp)"
	tmp_sec="$(mktemp)"
	# shellcheck disable=SC2064
	trap "rm -f -- '$tmp_cfg' '$tmp_sec'" RETURN

	render_config_toml "$printer_url" "$group_id" >"$tmp_cfg"
	render_secrets_env "$bot_token" >"$tmp_sec"

	pct push "$ctid" "$tmp_cfg" /etc/printbot/config.toml --perms 0644
	pct push "$ctid" "$tmp_sec" /etc/printbot/secrets.env --perms 0600
	pct exec "$ctid" -- chown printbot:printbot /etc/printbot/config.toml /etc/printbot/secrets.env

	log "Running printbot selftest as printbot user..."
	pct exec "$ctid" -- runuser -u printbot -- /opt/printbot/printbot selftest \
		--config /etc/printbot/config.toml \
		--secrets /etc/printbot/secrets.env || die "printbot selftest failed inside container ${ctid}"

	log "Enabling and starting printbot.service..."
	pct exec "$ctid" -- systemctl enable --now printbot.service
	pct exec "$ctid" -- systemctl is-active --quiet printbot.service || die "printbot.service failed to start"

	local ct_ip
	ct_ip="$(pct exec "$ctid" -- hostname -I 2>/dev/null | awk '{print $1}')"
	wt_msg "printbot installation complete!\n\nContainer ID: ${ctid}\nIP Address: ${ct_ip:-DHCP}\nBot: @${bot_username}\nPrinter: ${printer_url}\nGroup ID: ${group_id}\n\nTo update later, run 'update' inside CT ${ctid} or use /update in Telegram."
}

run_install_flow() {
	local mode="$1"
	local ctid hostname rootfs_storage template_storage bridge ip_mode static_ip gateway dns_server cores ram_mb disk_gb

	ctid="$(next_free_ctid)"
	hostname="$DEFAULT_HOSTNAME"
	bridge="$DEFAULT_BRIDGE"
	ip_mode="dhcp"
	static_ip=""
	gateway=""
	dns_server=""
	cores="$DEFAULT_CORES"
	ram_mb="$DEFAULT_RAM_MB"
	disk_gb="$DEFAULT_DISK_GB"

	if [[ "$mode" == "default" ]]; then
		rootfs_storage="$(select_storage rootdir auto)"
		template_storage="$(select_storage vztmpl auto)"
	else
		while true; do
			ctid="$(wt_input "Container ID (CTID):" "$ctid")" || die "setup cancelled"
			if [[ "$ctid" =~ ^[0-9]+$ && "$ctid" -ge 100 ]] && ! pct status "$ctid" >/dev/null 2>&1 && ! qm status "$ctid" >/dev/null 2>&1; then
				break
			fi
			wt_msg "CTID '${ctid}' is invalid or already in use."
		done
		hostname="$(wt_input "Hostname:" "$hostname")" || die "setup cancelled"
		[[ -n "$hostname" ]] || die "hostname cannot be empty"
		rootfs_storage="$(select_storage rootdir prompt)"
		template_storage="$(select_storage vztmpl auto)"
		bridge="$(wt_input "Network bridge:" "$bridge")" || die "setup cancelled"

		ip_mode="$(wt_menu "IPv4 configuration:" "dhcp" "Automatic (DHCP)" "static" "Static IPv4 address")" || die "setup cancelled"
		if [[ "$ip_mode" == "static" ]]; then
			while true; do
				static_ip="$(wt_input "Static IPv4 CIDR (e.g. 192.168.2.50/24):" "")" || die "setup cancelled"
				[[ "$static_ip" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+/[0-9]+$ ]] && break
				wt_msg "Invalid CIDR format '${static_ip}'. Example: 192.168.2.50/24"
			done
			while true; do
				gateway="$(wt_input "IPv4 Gateway (e.g. 192.168.2.1):" "")" || die "setup cancelled"
				[[ "$gateway" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] && break
				wt_msg "Invalid IPv4 gateway '${gateway}'."
			done
		fi

		dns_server="$(wt_input "DNS server IP (leave blank for host default):" "")" || die "setup cancelled"
		cores="$(wt_input "CPU cores:" "$cores")" || die "setup cancelled"
		ram_mb="$(wt_input "Memory (MB):" "$ram_mb")" || die "setup cancelled"
		disk_gb="$(wt_input "Root disk size (GB):" "$disk_gb")" || die "setup cancelled"
	fi

	local net_desc="$ip_mode"
	if [[ "$ip_mode" == "static" ]]; then
		net_desc="${static_ip} (gw ${gateway})"
	fi
	wt_yesno "Ready to create LXC container:\n\nCTID: ${ctid}\nHostname: ${hostname}\nStorage: ${rootfs_storage}\nTemplate Storage: ${template_storage}\nBridge: ${bridge}\nNetwork: ${net_desc}\nResources: ${cores} core, ${ram_mb} MB RAM, ${disk_gb} GB disk\n\nNext: validate Telegram token, printer IPP connection, and Group ID before creating the container.\n\nProceed?" || die "setup cancelled by user"

	local token_pair bot_token bot_username printer_url group_id
	token_pair="$(prompt_bot_token)"
	IFS=$'\t' read -r bot_token bot_username <<<"$token_pair"
	printer_url="$(prompt_printer_url)"
	group_id="$(prompt_group_id "$bot_token" "$bot_username")"

	provision_container "$ctid" "$hostname" "$rootfs_storage" "$template_storage" "$bridge" "$ip_mode" "$static_ip" "$gateway" "$dns_server" "$cores" "$ram_mb" "$disk_gb"

	finalize_container_config "$ctid" "$printer_url" "$group_id" "$bot_token" "$bot_username"
}

run_update_flow() {
	local menu_items=()
	local cid status name
	while IFS= read -r line; do
		[[ -n "$line" ]] || continue
		cid="$(awk '{print $1}' <<<"$line")"
		status="$(awk '{print $2}' <<<"$line")"
		name="$(awk '{print $NF}' <<<"$line")"
		menu_items+=("$cid" "${name} (${status})")
	done < <(pct list 2>/dev/null | tail -n +2)

	[[ "${#menu_items[@]}" -gt 0 ]] || die "no LXC containers found on this Proxmox host"

	local ctid
	ctid="$(wt_menu "Select the printbot LXC container to update:" "${menu_items[@]}")" || die "update cancelled"

	if ! pct status "$ctid" | grep -q "running"; then
		log "Starting container ${ctid}..."
		pct start "$ctid"
		sleep 3
	fi

	pct exec "$ctid" -- test -x /usr/local/bin/update || die "container ${ctid} does not have /usr/local/bin/update"
	log "Updating printbot inside container ${ctid}..."
	pct exec "$ctid" -- /usr/local/bin/update
	wt_msg "Container ${ctid} updated successfully! Existing config and secrets were preserved."
}

main() {
	require_proxmox_host
	local action
	action="$(wt_menu "Select an action:" \
		"default" "Install (Default: 1 core, 256MB RAM, 2GB disk, DHCP)" \
		"advanced" "Install (Advanced: custom CTID, static IP, sizing)" \
		"update" "Update existing printbot container")" || exit 0

	case "$action" in
	default)
		run_install_flow "default"
		;;
	advanced)
		run_install_flow "advanced"
		;;
	update)
		run_update_flow
		;;
	*)
		die "unknown action: ${action}"
		;;
	esac
}

if [[ "${#BASH_SOURCE[@]}" -eq 0 || "${BASH_SOURCE[0]}" == "${0}" ]]; then
	main "$@"
fi
