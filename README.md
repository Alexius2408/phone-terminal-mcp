<div align="center">

<div align="center">
  <span style="font-size: 2.7em; font-weight: bold;">Phone Terminal MCP</span>
</div>
<br>
<a href="https://github.com/Alexius2408/phone-terminal-mcp/releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/Alexius2408/phone-terminal-mcp"></a>
<img alt="Android" src="https://img.shields.io/badge/Android-Termux-3DDC84?logo=android&logoColor=white">

---

### Let Claude use the terminal on your phone.

<br/>

A Claude connector that lets Claude run Termux commands on your Android phone. You decide what runs.

<sub>Built with the help of [Claude Code](https://claude.com/claude-code).</sub>

</div>

---

## Why I built this

Claude is good at setting things up on a PC: it runs commands, reads the output and fixes what's wrong. I wanted the same on my phone, without copying every command into Termux myself.

## How you stay in control

- **Allow list:** commands on your list (like `ls`, `cat`, `git`) run at once, but only inside `~/claude`.
- **Everything else asks first:** you get a notification with the exact command and tap **Allow** or **Cancel**.
- **Blocked files:** the settings files of your connectors can never be read or changed.
- **Shizuku commands** (ADB rights) always ask. They only work if Shizuku is installed.

You change the allow list in the settings app.

## What Claude can do

- Run commands and long jobs (builds, `pkg install`, `git clone`)
- Read, write and edit files
- Run commands with ADB rights through Shizuku (if you have it)

## Install

Open Termux and run:

```
curl -fsSL https://raw.githubusercontent.com/Alexius2408/phone-terminal-mcp/main/install.sh | bash
```

It guides you through everything step by step and also installs the [settings app](https://github.com/Alexius2408/mcp-settings) if you don't have it yet.

No Shizuku? The installer asks once. You can install it later with the **Install Shizuku** button in the settings app.

> **Adding it in Claude:** leave everything else (advanced settings, OAuth client ID/secret, headers) empty, just as it is. After the password, tap **Authorize**. If it doesn't connect, tap **Connect** again – a new address often needs a moment, so 5 to 10 tries are normal. If it still doesn't work after that, something is broken: check the connector's **Logs** tab in the settings app.

## Uninstall

Open Termux and run:

```
curl -fsSL https://raw.githubusercontent.com/Alexius2408/phone-terminal-mcp/main/uninstall.sh | bash
```

It removes Phone Terminal MCP step by step, the same way it was installed: services, programs, settings, logins and logs. At the end it shows you how to remove the connector in Claude and the machine in Tailscale.

## How it works

1. **phone-terminal-mcp** runs in Termux and checks every command against your rules.
2. **A login page** in front of it only lets Claude in with your password.
3. **Tailscale Funnel** gives it an https address so Claude can reach it.

## Disclaimer

This is an independent project and is **not affiliated with Anthropic**. Claude can only do what you allow, but read the command before you tap Allow.

## License

[CC BY-NC-SA 4.0](LICENSE) © 2026 Alexius2408

You can use, change and share it for free, as long as you don't make money with it and share your changes under the same license.
