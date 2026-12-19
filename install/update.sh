#!/usr/bin/env bash
set -euo pipefail

REPO="${PRINTBOT_REPO:-dinhdkhoa/printbot}"
GITHUB_API_BASE="${PRINTBOT_GITHUB_API_BASE:-https://api.github.com}"
GITHUB_API_BASE="${GITHUB_API_BASE%/}"
BIN_DIR="${PRINTBOT_BIN_DIR:-/opt/printbot}"
BIN_PATH="${BIN_DIR}/printbot"
BACKUP_PATH="${BIN_PATH}.old"
SYMLINK_PATH="${PRINTBOT_SYMLINK:-/usr/local/bin/printbot}"
CONFIG_PATH="${PRINTBOT_CONFIG:-/etc/printbot/config.toml}"
SECRETS_PATH="${PRINTBOT_SECRETS:-/etc/printbot/secrets.env}"
SERVICE_NAME="${PRINTBOT_SERVICE:-printbot}"
SERVICE_USER="${PRINTBOT_USER:-printbot}"
SERVICE_GROUP="${PRINTBOT_GROUP:-printbot}"

log() {
	printf '[update] %s\n' "$*"
}

die() {
	printf '[update] ERROR: %s\n' "$*" >&2
	exit 1
}

detect_arch() {
	local raw="${PRINTBOT_ARCH:-$(uname -m)}"
	case "$raw" in
	x86_64 | amd64)
		printf 'amd64\n'
		;;
	aarch64 | arm64)
		printf 'arm64\n'
		;;
	*)
		die "unsupported architecture: ${raw} (supported: amd64, arm64)"
		;;
	esac
}

# Parse tag_name, asset browser_download_url, and SHA256SUMS URL from GitHub release JSON.
parse_release_json() {
	local target_asset="$1"
	awk -v target="$target_asset" '
	BEGIN {
		RS = "\0"
		depth = 0
		in_str = 0
		esc = 0
	}
	{
		s = $0
		n = length(s)
		str = ""
		for (i = 1; i <= n; i++) {
			c = substr(s, i, 1)
			if (in_str) {
				if (esc) {
					if (c == "/" || c == "\"" || c == "\\") {
						str = str c
					} else {
						str = str "\\" c
					}
					esc = 0
				} else if (c == "\\") {
					esc = 1
				} else if (c == "\"") {
					in_str = 0
					# Look ahead for colon to distinguish key vs value
					j = i + 1
					while (j <= n && substr(s, j, 1) ~ /[ \t\r\n]/) {
						j++
					}
					if (j <= n && substr(s, j, 1) == ":") {
						pending_key[depth] = str
						expect_val[depth] = 0
					} else if (expect_val[depth]) {
						k = pending_key[depth]
						if (depth == 1 && k == "tag_name") {
							tag = str
						} else if (depth == 2) {
							if (k == "name") cur_name = str
							if (k == "browser_download_url") cur_url = str
						}
						expect_val[depth] = 0
					}
				} else {
					str = str c
				}
				continue
			}

			if (c == "\"") {
				in_str = 1
				str = ""
			} else if (c == ":") {
				expect_val[depth] = 1
			} else if (c == "{") {
				expect_val[depth] = 0
				depth++
				pending_key[depth] = ""
				expect_val[depth] = 0
				if (depth == 2) {
					cur_name = ""
					cur_url = ""
				}
			} else if (c == "}") {
				if (depth == 2) {
					if (cur_name == target && cur_url != "") asset_url = cur_url
					if (cur_name == "SHA256SUMS" && cur_url != "") sums_url = cur_url
				}
				delete pending_key[depth]
				delete expect_val[depth]
				depth--
			} else if (c == "," || c == "[" || c == "]") {
				expect_val[depth] = 0
				if (c == ",") pending_key[depth] = ""
			} else if (c !~ /[ \t\r\n]/) {
				expect_val[depth] = 0
			}
		}
	}
	END {
		printf "%s\n%s\n%s\n", tag, asset_url, sums_url
	}'
}

main() {
	local arch asset_name release_url release_json
	arch="$(detect_arch)"
	asset_name="printbot-linux-${arch}"
	release_url="${GITHUB_API_BASE}/repos/${REPO}/releases/latest"

	log "Checking latest release for ${REPO} (${arch})..."
	release_json="$(curl -fsSL \
		-H "Accept: application/vnd.github+json" \
		-H "User-Agent: printbot-updater" \
		"$release_url")" || die "failed to fetch latest release metadata from ${release_url}"

	local tag_name="" asset_url="" sums_url=""
	{
		IFS= read -r tag_name || true
		IFS= read -r asset_url || true
		IFS= read -r sums_url || true
	} < <(printf '%s' "$release_json" | parse_release_json "$asset_name")

	[[ -n "$tag_name" ]] || die "release JSON missing tag_name"
	[[ -n "$asset_url" ]] || die "release ${tag_name} missing asset ${asset_name}"
	[[ -n "$sums_url" ]] || die "release ${tag_name} missing SHA256SUMS"

	if [[ -x "$BIN_PATH" ]]; then
		local cur_ver
		cur_ver="$("$BIN_PATH" version 2>/dev/null || echo "unknown")"
		log "Current version: ${cur_ver}"
	fi
	log "Latest release: ${tag_name}"

	tmp_dir="$(mktemp -d)"
	staged_bin=""
	staged_backup=""
	cleanup() {
		rm -rf -- "${tmp_dir:-}" "${staged_bin:-}" "${staged_backup:-}"
	}
	trap cleanup EXIT

	log "Downloading ${asset_name} and SHA256SUMS..."
	curl -fsSL -H "User-Agent: printbot-updater" -o "${tmp_dir}/${asset_name}" "$asset_url" ||
		die "failed to download ${asset_name}"
	curl -fsSL -H "User-Agent: printbot-updater" -o "${tmp_dir}/SHA256SUMS" "$sums_url" ||
		die "failed to download SHA256SUMS"

	grep -E "^[0-9a-fA-F]{64}[[:space:]]+(\*|\./)?${asset_name}$" "${tmp_dir}/SHA256SUMS" >"${tmp_dir}/SHA256SUMS.target" || true
	[[ -s "${tmp_dir}/SHA256SUMS.target" ]] || die "SHA256SUMS missing entry for ${asset_name}"

	log "Verifying SHA-256 checksum..."
	(cd "$tmp_dir" && sha256sum -c SHA256SUMS.target) || die "SHA-256 checksum verification failed"

	mkdir -p "$BIN_DIR"
	staged_bin="$(mktemp "${BIN_DIR}/.printbot.candidate.XXXXXX")"
	cp "${tmp_dir}/${asset_name}" "$staged_bin"
	chmod 0755 "$staged_bin"

	log "Running candidate selftest..."
	"$staged_bin" selftest --config "$CONFIG_PATH" --secrets "$SECRETS_PATH" ||
		die "candidate selftest failed; aborting without modifying existing binary or config"

	if [[ -e "$BIN_PATH" ]]; then
		staged_backup="$(mktemp "${BIN_DIR}/.printbot.old.XXXXXX")"
		cp -p "$BIN_PATH" "$staged_backup"
		mv -f "$staged_backup" "$BACKUP_PATH"
		staged_backup=""
	fi

	mv -f "$staged_bin" "$BIN_PATH"
	staged_bin=""

	if [[ -n "$SYMLINK_PATH" ]]; then
		local symlink_dir
		symlink_dir="$(dirname "$SYMLINK_PATH")"
		if [[ -d "$symlink_dir" && -w "$symlink_dir" ]]; then
			ln -sf "$BIN_PATH" "$SYMLINK_PATH"
		fi
	fi

	if [[ "$(id -u)" -eq 0 ]] && id -u "$SERVICE_USER" >/dev/null 2>&1 && getent group "$SERVICE_GROUP" >/dev/null 2>&1; then
		chown "${SERVICE_USER}:${SERVICE_GROUP}" "$BIN_DIR" "$BIN_PATH"
		if [[ -e "$BACKUP_PATH" ]]; then
			chown "${SERVICE_USER}:${SERVICE_GROUP}" "$BACKUP_PATH"
		fi
	fi

	log "Restarting ${SERVICE_NAME} service..."
	systemctl restart "$SERVICE_NAME" || die "failed to restart ${SERVICE_NAME}"

	log "Updated successfully to ${tag_name}."
}

main "$@"
