#!/data/data/com.termux/files/usr/bin/bash
# Installs Phone Terminal MCP:
#   curl -fsSL https://raw.githubusercontent.com/Alexius2408/phone-terminal-mcp/main/install.sh | bash
set -euo pipefail

NAME=phone-terminal-mcp
TITLE="Phone Terminal MCP"
REPO_NAME=phone-terminal-mcp
BINS=(phone-terminal-mcp)
PORT_MCP=8086 PORT_GATE=8087 PORT_TLS=18446
HOST=phone-terminal
TOKEN_KEY=PT_TOKEN

server_cmd() { printf '%s serve' "$BIN/phone-terminal-mcp"; }

write_env_keys() {
	local f=$1
	mkdir -p "$HOME/claude"
	if [ -f "$f" ]; then
		sed -i "s/^PT_ADDR=.*/PT_ADDR=\"127.0.0.1:$MCP_PORT\"/" "$f"
		return
	fi
	write_env "$f" "PT_TOKEN=$TOKEN" "PT_ADDR=127.0.0.1:$MCP_PORT" "PT_LOG_LEVEL=info" \
		"PT_FREE_COMMANDS=cd,mkdir,touch,ls,pwd,cat,head,tail,wc,grep,find,stat,file,du,df,echo,date,whoami,uname,which,git,go,sort,diff" \
		"PT_BLOCKED_PATHS=" "PT_RISH_RUN=ask" "PT_APPROVAL_SECONDS=90" "PT_RUN_TIMEOUT=60" "PT_MAX_ASKS_PER_MINUTE=6"
	say "Claude works in ${B}~/claude${N}. Commands on the allow list run there without asking; you can change the list in the settings app."
}

after_install() {
	shizuku_setup "commands with ADB rights (like a computer with adb would have)."
}

_c=$(mktemp "${TMPDIR:-/data/data/com.termux/files/usr/tmp}/amcp-c.XXXXXX")
if [ -n "${AMCP_LOCAL_SRC:-}" ]; then
	cp "$AMCP_LOCAL_SRC/mcp-settings/scripts/connector.sh" "$_c"
elif [ -n "${AMCP_GH_TOKEN:-}" ]; then
	curl -fsSL -H "Authorization: Bearer $AMCP_GH_TOKEN" -H 'Accept: application/vnd.github.raw' \
		"https://api.github.com/repos/${AMCP_OWNER:-Alexius2408}/mcp-settings/contents/scripts/connector.sh?ref=main" -o "$_c"
else
	curl -fsSL "https://raw.githubusercontent.com/${AMCP_OWNER:-Alexius2408}/mcp-settings/main/scripts/connector.sh" -o "$_c"
fi
. "$_c"
rm -f "$_c"
connector_main "$@"
