package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Tier says what has to happen before something runs.
type Tier string

const (
	TierFree    Tier = "free"    // runs right away
	TierAsk     Tier = "ask"     // phone notification, can be made free via the free list
	TierAlways  Tier = "always"  // phone notification, can never be made free (ADB rights)
	TierRefused Tier = "refused" // never runs
)

// Decision is the result of classifying one request.
type Decision struct {
	Tier   Tier
	Reason string
	// for commands
	Argv    []string // set when the command can run without a shell (free tier)
	Shell   string   // the command passed to bash -c (ask tier)
	Cwd     string   // working folder the command runs in
	NewCwd  string   // set when the command is a plain cd
	Display string   // what the approval notification shows
}

// Commands that can run arbitrary code, write files, or reach the network.
// They are never free, even if somebody puts them on the free list.
var neverFree = map[string]bool{}

func init() {
	for _, n := range strings.Fields(`sh bash dash zsh fish ash ksh busybox toybox env exec eval command builtin source
	sudo su tsu rish python python2 python3 node nodejs deno bun perl ruby lua luajit php java dalvikvm app_process
	awk gawk mawk nawk sed vi vim nvim nano emacs ed less more most man xargs parallel nohup setsid timeout nice ionice
	watch strace ltrace gdb make cmake ninja meson go cargo rustc rustup gcc clang cc c++ g++ ld npm npx pnpm yarn pip pip3
	pipx apt apt-get dpkg curl wget aria2c nc ncat netcat socat ssh scp sftp rsync telnet ftp tar unzip zip gzip gunzip
	7z xz bzip2 am pm cmd settings input screencap svc dumpsys monkey rm mv cp chmod chown chgrp ln rmdir dd
	tee truncate shred kill pkill killall crontab at batch mount umount chroot proot proot-distro tmux screen script
	expect git-shell sqlite3 openssl gpg base64 xxd install patch phone-terminal phone-terminal-mcp`) {
		neverFree[n] = true
	}
}

var reSafeName = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)

// ---- tokenizer -------------------------------------------------------------

type token struct {
	text  string
	start int // byte offset in the command
	end   int
	op    bool // && (the only operator the tokenizer returns)
	glob  bool // contained an unquoted * ? [ or {
	tilde bool // started with an unquoted ~
}

var errShellSyntax = errors.New("shell syntax")

// tokenize splits a command into words without running a shell. It refuses
// anything a shell would interpret: pipes, ;, &, redirects, $, `, (), newlines,
// comments. The only operator it understands is &&, which callers use for
// "cd DIR && …".
func tokenize(cmd string) ([]token, string, error) {
	var toks []token
	var cur strings.Builder
	inWord := false
	start := 0
	var glob, tilde bool
	flush := func(end int) {
		if inWord {
			toks = append(toks, token{text: cur.String(), start: start, end: end, glob: glob, tilde: tilde})
			cur.Reset()
			inWord = false
			glob, tilde = false, false
		}
	}
	begin := func(i int) {
		if !inWord {
			inWord = true
			start = i
		}
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case c == ' ' || c == '\t':
			flush(i)
		case c == '&' && i+1 < len(cmd) && cmd[i+1] == '&':
			flush(i)
			toks = append(toks, token{text: "&&", start: i, end: i + 2, op: true})
			i++
		case c == '\'':
			begin(i)
			j := strings.IndexByte(cmd[i+1:], '\'')
			if j < 0 {
				return nil, "unclosed quote", errShellSyntax
			}
			cur.WriteString(cmd[i+1 : i+1+j])
			i += j + 1
		case c == '"':
			begin(i)
			j := i + 1
			for ; j < len(cmd) && cmd[j] != '"'; j++ {
				switch cmd[j] {
				case '$', '`':
					return nil, "$ or ` inside double quotes", errShellSyntax
				case '\\':
					if j+1 < len(cmd) && (cmd[j+1] == '"' || cmd[j+1] == '\\') {
						j++
						cur.WriteByte(cmd[j])
						continue
					}
					return nil, "backslash escape", errShellSyntax
				case '\n':
					return nil, "newline", errShellSyntax
				}
				cur.WriteByte(cmd[j])
			}
			if j >= len(cmd) {
				return nil, "unclosed quote", errShellSyntax
			}
			i = j
		case c == '\\':
			if i+1 >= len(cmd) || cmd[i+1] == '\n' {
				return nil, "backslash at end of line", errShellSyntax
			}
			begin(i)
			cur.WriteByte(cmd[i+1])
			i++
		case strings.IndexByte("|&;<>()`$\n\r#!", c) >= 0:
			if c == '#' && inWord {
				cur.WriteByte(c) // a # inside a word is literal
				continue
			}
			if c == '!' && inWord {
				cur.WriteByte(c)
				continue
			}
			what := string(c)
			switch c {
			case '\n', '\r':
				what = "newline"
			case '#':
				what = "comment (#)"
			}
			return nil, "uses shell feature " + what, errShellSyntax
		case c == '*' || c == '?' || c == '[' || c == '{':
			begin(i)
			glob = true
			cur.WriteByte(c)
		case c == '~' && !inWord:
			begin(i)
			tilde = true
			cur.WriteByte(c)
		default:
			begin(i)
			cur.WriteByte(c)
		}
	}
	flush(len(cmd))
	return toks, "", nil
}

// ---- paths -----------------------------------------------------------------

// resolvePath makes p absolute (relative to cwd), expands ~ and follows
// symlinks as far as the path exists.
func resolvePath(p, cwd string) string {
	p = expandHome(p)
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	// resolve the deepest existing parent
	dir, rest := p, ""
	for i := 0; i < 64; i++ {
		parent := filepath.Dir(dir)
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(r, rest)
		}
		if parent == "/" || parent == "." {
			break
		}
	}
	return p
}

func within(p, root string) bool {
	if root == "" {
		return false
	}
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	if p == root {
		return true
	}
	return strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/")
}

// blockedBy returns the blocked pattern that covers p (p itself or any parent).
func blockedBy(p string, blocked []string) string {
	for q := p; ; q = filepath.Dir(q) {
		for _, pat := range blocked {
			if ok, _ := filepath.Match(pat, q); ok {
				return pat
			}
			// the pattern may itself contain a symlinked folder
			if r, err := filepath.EvalSymlinks(pat); err == nil && r == q {
				return pat
			}
		}
		if q == "/" || q == "." || q == "" {
			return ""
		}
	}
}

func inFreeRoots(p string, c *Config) bool {
	for _, r := range c.FreeRoots {
		if within(p, r) {
			return true
		}
	}
	return false
}

// PathDecision classifies a file tool's access to one path.
func classifyPath(path, cwd string, c *Config) (string, Tier, string) {
	if strings.TrimSpace(path) == "" {
		return "", TierRefused, "empty path"
	}
	abs := resolvePath(path, cwd)
	if pat := blockedBy(abs, c.Blocked); pat != "" {
		return abs, TierRefused, "this path is blocked (" + pat + ")"
	}
	if inFreeRoots(abs, c) {
		return abs, TierFree, "inside Claude's folder"
	}
	return abs, TierAsk, "outside Claude's folder"
}

// ---- command classification -----------------------------------------------

// classifyCommand decides how a shell command may run.
func classifyCommand(cmd, cwd string, c *Config) Decision {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return Decision{Tier: TierRefused, Reason: "empty command"}
	}
	if len(cmd) > 8000 {
		return Decision{Tier: TierRefused, Reason: "command longer than 8000 characters; write a script file instead"}
	}
	if strings.ContainsRune(cmd, 0) {
		return Decision{Tier: TierRefused, Reason: "command contains a NUL byte"}
	}
	toks, why, err := tokenize(cmd)
	if err != nil {
		return askShell(cmd, cwd, c, why)
	}
	// leading "cd DIR &&" parts change the working folder for the rest
	for len(toks) > 0 && !toks[0].op && toks[0].text == "cd" {
		end := len(toks)
		for i, t := range toks {
			if t.op {
				end = i
				break
			}
		}
		if end > 2 {
			return Decision{Tier: TierRefused, Reason: "cd takes one folder"}
		}
		target := "~"
		if end == 2 {
			if toks[1].glob {
				return askShell(cmd, cwd, c, "cd with a wildcard")
			}
			target = toks[1].text
		}
		abs := resolvePath(target, cwd)
		if pat := blockedBy(abs, c.Blocked); pat != "" {
			return Decision{Tier: TierRefused, Reason: "this folder is blocked (" + pat + ")"}
		}
		st, err := os.Stat(abs)
		if err != nil || !st.IsDir() {
			return Decision{Tier: TierRefused, Reason: "no such folder: " + abs}
		}
		cwd = abs
		if end == len(toks) {
			return Decision{Tier: TierFree, Reason: "cd only changes Claude's working folder", NewCwd: abs, Cwd: abs, Display: "cd " + abs}
		}
		if end+1 >= len(toks) {
			return Decision{Tier: TierRefused, Reason: "nothing after &&"}
		}
		rest := strings.TrimSpace(cmd[toks[end+1].start:])
		d := classifyCommand(rest, cwd, c)
		if d.NewCwd != "" {
			d.Display = "cd " + abs + " && " + d.Display
		}
		return d
	}
	for _, t := range toks {
		if t.op {
			return askShell(cmd, cwd, c, "chains commands with &&")
		}
	}
	argv := make([]string, len(toks))
	for i, t := range toks {
		argv[i] = t.text
		if t.glob {
			return askShell(cmd, cwd, c, "uses a wildcard (* ? [ {)")
		}
	}
	for i, t := range toks {
		if t.tilde {
			argv[i] = expandHome(t.text)
		}
	}
	name := argv[0]
	switch {
	case strings.ContainsRune(name, '/'):
		return askShell(cmd, cwd, c, "runs a program by path")
	case strings.ContainsRune(name, '='):
		return askShell(cmd, cwd, c, "sets an environment variable")
	case neverFree[name] || strings.HasPrefix(name, "termux-"):
		return askShell(cmd, cwd, c, name+" can run code, change files or use the network")
	case !c.FreeCommands[name]:
		return askShell(cmd, cwd, c, name+" is not on the free list")
	}
	if why := commandRule(argv); why != "" {
		return askShell(cmd, cwd, c, why)
	}
	if pat := blockedBy(cwd, c.Blocked); pat != "" {
		return Decision{Tier: TierRefused, Reason: "the working folder is blocked (" + pat + ")"}
	}
	if !inFreeRoots(cwd, c) {
		return askShell(cmd, cwd, c, "the working folder is outside Claude's folder")
	}
	for _, a := range argv[1:] {
		val := a
		if strings.HasPrefix(a, "-") {
			if strings.ContainsRune(a, '/') || strings.ContainsRune(a, '~') {
				return askShell(cmd, cwd, c, "an option contains a path: "+a)
			}
			continue
		}
		if i := strings.IndexByte(val, '='); i >= 0 && strings.ContainsRune(val[i:], '/') {
			val = val[i+1:]
		}
		abs := resolvePath(val, cwd)
		_, statErr := os.Lstat(abs)
		creates := name == "mkdir" || name == "touch"
		if !creates && !strings.ContainsRune(val, '/') && statErr != nil && val != "." && val != ".." {
			continue // a pattern, a word, a revision — not an existing path
		}
		if pat := blockedBy(abs, c.Blocked); pat != "" {
			return Decision{Tier: TierRefused, Reason: "uses a blocked path (" + pat + ")"}
		}
		if !inFreeRoots(abs, c) {
			return askShell(cmd, cwd, c, "uses a path outside Claude's folder: "+abs)
		}
	}
	argv = hardenArgv(argv)
	return Decision{Tier: TierFree, Reason: name + " is on the free list and stays inside Claude's folder", Argv: argv, Cwd: cwd, Display: cmd}
}

// askShell returns an ask decision unless the command visibly touches a
// blocked path. This scan is only a second line of defence: the approval
// notification is the real check for shell commands.
func askShell(cmd, cwd string, c *Config, why string) Decision {
	if pat := mentionsBlocked(cmd, cwd, c); pat != "" {
		return Decision{Tier: TierRefused, Reason: "the command uses a blocked path (" + pat + ")"}
	}
	if pat := blockedBy(cwd, c.Blocked); pat != "" {
		return Decision{Tier: TierRefused, Reason: "the working folder is blocked (" + pat + ")"}
	}
	return Decision{Tier: TierAsk, Reason: why, Shell: cmd, Cwd: cwd, Display: cmd}
}

var reWordSplit = regexp.MustCompile(`[\s|&;<>()` + "`" + `"'=,:@]+`)

func mentionsBlocked(cmd, cwd string, c *Config) string {
	norm := strings.NewReplacer("${HOME}", home(), "$HOME", home()).Replace(cmd)
	for _, w := range reWordSplit.Split(norm, -1) {
		w = strings.TrimSpace(w)
		if w == "" {
			continue
		}
		if !strings.ContainsAny(w, "/~") {
			if _, err := os.Lstat(filepath.Join(cwd, w)); err != nil {
				continue
			}
		}
		abs := resolvePath(strings.TrimRight(w, "*?"), cwd)
		if pat := blockedBy(abs, c.Blocked); pat != "" {
			return pat
		}
	}
	return ""
}

// commandRule refuses free use of options that can write files or run code.
func commandRule(argv []string) string {
	name, args := argv[0], argv[1:]
	hasFlag := func(prefixes ...string) string {
		for _, a := range args {
			for _, p := range prefixes {
				if a == p || (strings.HasPrefix(p, "--") && strings.HasPrefix(a, p+"=")) {
					return a
				}
			}
		}
		return ""
	}
	switch name {
	case "find":
		if f := hasFlag("-exec", "-execdir", "-ok", "-okdir", "-delete", "-fprint", "-fprint0", "-fprintf", "-fls"); f != "" {
			return "find " + f + " can run programs or change files"
		}
	case "sort":
		if f := hasFlag("-o", "--output", "--compress-program"); f != "" {
			return "sort " + f + " can write files or run programs"
		}
		for _, a := range args {
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a, 'o') {
				return "sort -o can write files"
			}
		}
	case "mkdir", "touch":
		allowed := map[string]bool{"mkdir": true, "-p": true, "-v": true, "--parents": true, "--verbose": true}
		if name == "touch" {
			allowed = map[string]bool{"-a": true, "-c": true, "-m": true, "--no-create": true}
		}
		n := 0
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				if !allowed[a] {
					return name + " " + a + " is not free (only " + map[string]string{"mkdir": "-p -v", "touch": "-a -c -m"}[name] + ")"
				}
				continue
			}
			n++
		}
		if n == 0 {
			return name + " without a name"
		}
	case "tree":
		if f := hasFlag("-o"); f != "" {
			return "tree -o writes a file"
		}
	case "date":
		if f := hasFlag("-s", "--set"); f != "" {
			return "date -s changes the clock"
		}
	case "sv":
		if len(args) == 0 || (args[0] != "status" && args[0] != "s") {
			return "only 'sv status' is free; starting, stopping and restarting services asks first"
		}
	case "pkg":
		if len(args) == 0 || (args[0] != "list-installed" && args[0] != "show") {
			return "only 'pkg list-installed' and 'pkg show' are free"
		}
	case "git":
		if len(args) == 0 {
			return ""
		}
		sub := args[0]
		rest := args[1:]
		for _, a := range rest {
			for _, bad := range []string{"--output", "--exec", "--upload-pack", "--receive-pack", "--config", "--ext-diff", "--textconv", "--open-files-in-pager", "-O"} {
				if a == bad || strings.HasPrefix(a, bad+"=") || (bad == "-O" && strings.HasPrefix(a, "-O")) {
					return "git option " + a + " can write files or run programs"
				}
			}
		}
		switch sub {
		case "status", "log", "diff", "show", "rev-parse", "ls-files", "blame", "shortlog", "describe":
		case "branch":
			for _, a := range rest {
				switch a {
				case "-a", "-r", "-v", "-vv", "--list", "--show-current", "--all", "--remotes", "--verbose":
				default:
					return "git branch with names can create or change branches"
				}
			}
		case "remote":
			for _, a := range rest {
				if a != "-v" && a != "--verbose" {
					return "only 'git remote -v' is free"
				}
			}
		default:
			return "git " + sub + " is not a read-only git command"
		}
	}
	return ""
}

// hardenArgv adds options so free git commands can't run code through a
// repository's own config (pager, fsmonitor, external diff, textconv).
func hardenArgv(argv []string) []string {
	if argv[0] != "git" {
		return argv
	}
	out := []string{"git", "--no-pager", "-c", "core.fsmonitor=", "-c", "core.pager=cat", "-c", "diff.external=",
		"-c", "core.hooksPath=/dev/null", "-c", "core.sshCommand=false", "-c", "protocol.allow=never"}
	if len(argv) > 1 {
		out = append(out, argv[1])
		switch argv[1] {
		case "diff", "show", "log", "blame":
			out = append(out, "--no-ext-diff", "--no-textconv")
			if argv[1] == "blame" {
				out = out[:len(out)-2]
				out = append(out, "--no-textconv")
			}
		}
		out = append(out, argv[2:]...)
	}
	return out
}

func describeTier(t Tier) string {
	switch t {
	case TierFree:
		return "runs without asking"
	case TierAsk:
		return "asks on the phone first"
	case TierAlways:
		return "always asks on the phone first"
	default:
		return "refused"
	}
}

func (d Decision) String() string {
	return fmt.Sprintf("%s (%s): %s", d.Tier, describeTier(d.Tier), d.Reason)
}
