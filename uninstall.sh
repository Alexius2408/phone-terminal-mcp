#!/data/data/com.termux/files/usr/bin/bash
# Removes Phone Terminal MCP:
#   curl -fsSL https://raw.githubusercontent.com/Alexius2408/phone-terminal-mcp/main/uninstall.sh | bash
set -euo pipefail

NAME=phone-terminal-mcp
TITLE="Phone Terminal MCP"
BINS=(phone-terminal-mcp)
CONNECTOR_ID=phoneterminal

extra_cleanup() {
	if [ -d "$HOME/claude" ] && [ -n "$(ls -A "$HOME/claude" 2>/dev/null)" ]; then
		say "The folder ${B}~/claude${N} has the files Claude worked on."
		if yes_no "Delete ~/claude too?" N; then remove_paths "$HOME/claude"; fi
	else
		rmdir "$HOME/claude" 2>/dev/null || true
	fi
}

_t=$(mktemp -d "${TMPDIR:-/data/data/com.termux/files/usr/tmp}/amcp-un.XXXXXX")
for _f in scripts/lib.sh scripts/uninstall.sh; do
	if [ -n "${AMCP_LOCAL_SRC:-}" ]; then
		cp "$AMCP_LOCAL_SRC/mcp-settings/$_f" "$_t/${_f#scripts/}"
	elif [ -n "${AMCP_GH_TOKEN:-}" ]; then
		curl -fsSL -H "Authorization: Bearer $AMCP_GH_TOKEN" -H 'Accept: application/vnd.github.raw' \
			"https://api.github.com/repos/${AMCP_OWNER:-Alexius2408}/mcp-settings/contents/$_f?ref=main" -o "$_t/${_f#scripts/}"
	else
		curl -fsSL "https://raw.githubusercontent.com/${AMCP_OWNER:-Alexius2408}/mcp-settings/main/$_f" -o "$_t/${_f#scripts/}"
	fi
done
. "$_t/lib.sh"
. "$_t/uninstall.sh"
rm -rf "$_t"

connector_uninstall "$@"
