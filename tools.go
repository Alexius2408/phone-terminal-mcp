package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type Server struct {
	cfg      *ConfigStore
	approver *Approver
	jobs     *JobManager
	audit    *Audit
	red      *Redactor
	execLock *sync.RWMutex
	cwdMu    sync.Mutex
	cwdFile  string
	state    string
	readMu   sync.Mutex
	readPos  map[string]int64 // job id → bytes already shown to Claude
}

func NewServer(cfg *ConfigStore, state string) *Server {
	os.MkdirAll(state, 0o700)
	red := &Redactor{}
	red.reload()
	lock := &sync.RWMutex{}
	jobs := NewJobManager(filepath.Join(state, "jobs"))
	s := &Server{
		cfg: cfg, jobs: jobs, execLock: lock, red: red, state: state,
		approver: NewApprover(filepath.Join(state, "approvals"), lock, jobs),
		audit:    &Audit{path: filepath.Join(state, "audit.log"), red: red},
		cwdFile:  filepath.Join(state, "cwd"),
		readPos:  map[string]int64{},
	}
	c := cfg.Get()
	os.MkdirAll(c.Workspace, 0o700)
	s.cleanTmp()
	return s
}

func (s *Server) cwd() string {
	s.cwdMu.Lock()
	defer s.cwdMu.Unlock()
	c := s.cfg.Get()
	b, err := os.ReadFile(s.cwdFile)
	p := strings.TrimSpace(string(b))
	if err != nil || p == "" {
		return c.Workspace
	}
	if st, err := os.Stat(p); err != nil || !st.IsDir() || blockedBy(p, c.Blocked) != "" {
		return c.Workspace
	}
	return p
}

func (s *Server) setCwd(p string) {
	s.cwdMu.Lock()
	defer s.cwdMu.Unlock()
	os.WriteFile(s.cwdFile, []byte(p+"\n"), 0o600)
}

// ---- tool definitions --------------------------------------------------------------

type toolDef struct {
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
}

func obj(props map[string]any, required ...string) map[string]any {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}

func typ(t, desc string) map[string]any {
	if desc == "" {
		return map[string]any{"type": t}
	}
	return map[string]any{"type": t, "description": desc}
}
func str(desc string) map[string]any  { return typ("string", desc) }
func num(desc string) map[string]any  { return typ("integer", desc) }
func boolean(d string) map[string]any { return typ("boolean", d) }

func ro(string) map[string]any { return map[string]any{"readOnlyHint": true} }
func rw(_ string, destructive bool) map[string]any {
	return map[string]any{"destructiveHint": destructive}
}

// ---- dispatch -----------------------------------------------------------------------------

type args map[string]any

func (a args) str(k string) string {
	if v, ok := a[k].(string); ok {
		return v
	}
	return ""
}

func (a args) int(k string, def int) int {
	switch v := a[k].(type) {
	case float64:
		return int(v)
	case string:
		var n int
		if _, err := fmt.Sscan(v, &n); err == nil {
			return n
		}
	}
	return def
}

func (a args) bool(k string) bool {
	v, _ := a[k].(bool)
	return v
}

func (a args) strs(k string) []string {
	var out []string
	if l, ok := a[k].([]any); ok {
		for _, x := range l {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func (s *Server) callTool(ctx context.Context, name string, raw json.RawMessage) toolResult {
	var a args
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &a); err != nil {
			return errResult("invalid arguments: %v", err)
		}
	}
	if a == nil {
		a = args{}
	}
	start := time.Now()
	var res toolResult
	func() {
		defer func() {
			if r := recover(); r != nil {
				res = errResult("internal error: %v", r)
			}
		}()
		res = s.dispatch(ctx, name, a, start)
	}()
	for i := range res.Content {
		if t, ok := res.Content[i]["text"].(string); ok {
			res.Content[i]["text"] = s.red.Redact(t)
		}
	}
	return res
}

func (s *Server) dispatch(ctx context.Context, name string, a args, start time.Time) toolResult {
	switch name {
	case "status":
		return s.toolStatus(ctx, a.bool("verbose"))
	case "apply_patch":
		return s.toolApplyPatch(ctx, a, start)
	case "run":
		return s.toolRun(ctx, a, start)
	case "check_command":
		return s.toolCheck(a)
	case "job_start":
		return s.toolJobStart(ctx, a, start)
	case "job_output":
		return s.toolJobOutput(a)
	case "job_list":
		return s.toolJobList()
	case "job_kill":
		if err := s.jobs.Kill(a.str("id")); err != nil {
			return errResult("%v", err)
		}
		s.audit.Log(AuditEntry{Tool: name, Decision: "free", What: a.str("id")})
		return textResult("stopping job " + a.str("id"))
	case "list_dir":
		return s.toolListDir(ctx, a, start)
	case "read_file":
		return s.toolReadFile(ctx, a, start)
	case "write_file":
		return s.toolWriteFile(ctx, a, start)
	case "edit_file":
		return s.toolEditFile(ctx, a, start)
	case "shizuku_status":
		_, msg := shizukuStatus(ctx, s.cfg.Get())
		return textResult(msg)
	case "app_list":
		return s.toolAppList(ctx, a)
	case "app_info":
		pkg := a.str("package")
		if !rePackage.MatchString(pkg) {
			return errResult("not a package name: %q", pkg)
		}
		out, err := appInfo(ctx, s.cfg.Get(), pkg)
		if err != nil {
			return errResult("%v", err)
		}
		return textResult(out)
	case "rish_run":
		return s.toolRish(ctx, a, start)
	}
	return errResult("unknown tool %q", name)
}

// approve asks on the phone; budget keeps the whole tool call under claude.ai's
// 4-minute limit.
func (s *Server) approve(ctx context.Context, start time.Time, reserve time.Duration, tool string, req ApprovalRequest) error {
	cfg := s.cfg.Get()
	left := 225*time.Second - time.Since(start) - reserve
	t := time.Duration(cfg.ApprovalSeconds) * time.Second
	if left < t {
		t = left
	}
	if t < 15*time.Second {
		return errors.New("not enough time left in this call to ask on the phone — try again")
	}
	req.Timeout = t
	ok, decision, err := s.approver.Ask(ctx, req, cfg.MaxAsksPerMinute)
	s.audit.Log(AuditEntry{Tool: tool, Tier: req.Tier, Decision: decision, What: req.Title + ": " + req.Body})
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("not allowed")
	}
	return nil
}

func (s *Server) resolveCwd(a args) (string, error) {
	cfg := s.cfg.Get()
	cwd := s.cwd()
	if p := a.str("cwd"); p != "" {
		abs := resolvePath(p, cwd)
		if pat := blockedBy(abs, cfg.Blocked); pat != "" {
			return "", fmt.Errorf("this folder is blocked (%s)", pat)
		}
		if st, err := os.Stat(abs); err != nil || !st.IsDir() {
			return "", fmt.Errorf("no such folder: %s", abs)
		}
		cwd = abs
	}
	return cwd, nil
}

func formatRun(r RunResult, d Decision) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit %d · %.1fs · %s · %s", r.ExitCode, r.Duration.Seconds(), d.Tier, shortHome(d.Cwd))
	if r.TimedOut {
		b.WriteString(" · TIMED OUT (stopped) — use job_start for long commands")
	}
	if r.Truncated {
		b.WriteString(" · output shortened")
	}
	b.WriteString("\n")
	if strings.TrimSpace(r.Output) == "" {
		b.WriteString("(no output)")
	} else {
		b.WriteString(r.Output)
	}
	return b.String()
}

func (s *Server) toolRun(ctx context.Context, a args, start time.Time) toolResult {
	cfg := s.cfg.Get()
	cwd, err := s.resolveCwd(a)
	if err != nil {
		return errResult("%v", err)
	}
	timeout := a.int("timeout_seconds", cfg.RunTimeout)
	timeout = max(5, min(timeout, cfg.MaxRunTimeout))
	d := classifyCommand(a.str("command"), cwd, cfg)
	switch d.Tier {
	case TierRefused:
		s.audit.Log(AuditEntry{Tool: "run", Tier: d.Tier, Decision: "refused", What: a.str("command")})
		return errResult("refused: %s", d.Reason)
	case TierFree:
		if d.NewCwd != "" {
			s.setCwd(d.NewCwd)
			s.audit.Log(AuditEntry{Tool: "run", Tier: d.Tier, Decision: "free", What: d.Display})
			return textResult("working folder: " + d.NewCwd)
		}
		s.execLock.RLock()
		r := runFree(ctx, d, time.Duration(timeout)*time.Second)
		s.execLock.RUnlock()
		s.audit.Log(AuditEntry{Tool: "run", Tier: d.Tier, Decision: "free", What: d.Display, Exit: &r.ExitCode, Millis: r.Duration.Milliseconds()})
		return textResult(s.clipRun(r, d))
	}
	note := ""
	body := fmt.Sprintf("%s\n\nFolder: %s\nWhy it asks: %s\nTime limit: %ds%s", d.Shell, d.Cwd, d.Reason, timeout, note)
	if err := s.approve(ctx, start, time.Duration(timeout)*time.Second, "run", ApprovalRequest{Kind: "TERMUX", Tier: TierAsk, Title: "Run command?", Body: body}); err != nil {
		return errResult("not run: %v", err)
	}
	s.execLock.RLock()
	r := runShell(ctx, d.Shell, d.Cwd, time.Duration(timeout)*time.Second)
	s.execLock.RUnlock()
	s.audit.Log(AuditEntry{Tool: "run", Tier: d.Tier, Decision: "ran", What: d.Shell, Exit: &r.ExitCode, Millis: r.Duration.Milliseconds()})
	return textResult(s.clipRun(r, d))
}

func (s *Server) toolCheck(a args) toolResult {
	cwd, err := s.resolveCwd(a)
	if err != nil {
		return errResult("%v", err)
	}
	cfg := s.cfg.Get()
	d := classifyCommand(a.str("command"), cwd, cfg)
	return textResult(fmt.Sprintf("%s\nfolder: %s", d.String(), d.Cwd))
}

func (s *Server) toolJobStart(ctx context.Context, a args, start time.Time) toolResult {
	cfg := s.cfg.Get()
	cwd, err := s.resolveCwd(a)
	if err != nil {
		return errResult("%v", err)
	}
	d := classifyCommand(a.str("command"), cwd, cfg)
	switch {
	case d.Tier == TierRefused:
		return errResult("refused: %s", d.Reason)
	case d.NewCwd != "":
		return errResult("cd alone does nothing in the background — use run for cd")
	case d.Tier == TierAsk:
		note := ""
		body := fmt.Sprintf("%s\n\nFolder: %s\nRuns in the BACKGROUND (no time limit)\nWhy it asks: %s%s", d.Shell, d.Cwd, d.Reason, note)
		if err := s.approve(ctx, start, 5*time.Second, "job_start", ApprovalRequest{Kind: "TERMUX", Tier: TierAsk, Title: "Start background job?", Body: body}); err != nil {
			return errResult("not started: %v", err)
		}
	}
	s.execLock.RLock()
	meta, err := s.jobs.Start(d)
	s.execLock.RUnlock()
	if err != nil {
		return errResult("could not start: %v", err)
	}
	s.audit.Log(AuditEntry{Tool: "job_start", Tier: d.Tier, Decision: "started " + meta.ID, What: d.Display})
	return textResult(fmt.Sprintf("started job %s (%s) in %s — read it with job_output", meta.ID, d.Tier, d.Cwd))
}

func (s *Server) toolJobOutput(a args) toolResult {
	id := a.str("id")
	st, err := s.jobs.Status(id)
	if err != nil {
		return errResult("%v", err)
	}
	if w := min(a.int("wait_seconds", 0), 50); w > 0 && st.Running {
		deadline := time.Now().Add(time.Duration(w) * time.Second)
		for st.Running && time.Now().Before(deadline) {
			time.Sleep(time.Second)
			if st, err = s.jobs.Status(id); err != nil {
				return errResult("%v", err)
			}
		}
	}
	maxc := max(500, min(a.int("max_chars", 4000), 80000))
	// default: everything new since the last read (only its tail if it is long)
	s.readMu.Lock()
	from, seen := s.readPos[id]
	s.readMu.Unlock()
	if _, ok := a["offset"]; ok {
		from = int64(max(0, a.int("offset", 0)))
	} else if !seen {
		from = 0
	}
	skipped := int64(0)
	if st.Bytes-from > int64(maxc) {
		skipped = st.Bytes - int64(maxc) - from
		from = st.Bytes - int64(maxc)
	}
	out, next, err := s.jobs.Output(id, from, maxc)
	if err != nil {
		return errResult("%v", err)
	}
	s.readMu.Lock()
	s.readPos[id] = next
	s.readMu.Unlock()
	state := "running"
	if !st.Running {
		state = "done"
		if st.ExitCode != nil {
			state = fmt.Sprintf("done, exit %d", *st.ExitCode)
			if *st.ExitCode == -1 {
				state = "stopped (killed or Termux restarted)"
			}
		}
	}
	head := fmt.Sprintf("%s · %s · %s new", st.ID, state, humanSize(next-from))
	if skipped > 0 {
		head += fmt.Sprintf(" · %s before skipped (offset %d)", humanSize(skipped), from-skipped)
	}
	if strings.TrimSpace(out) == "" {
		out = "(no new output)"
	}
	return textResult(head + "\n" + out)
}

func (s *Server) toolJobList() toolResult {
	list := s.jobs.List()
	if len(list) == 0 {
		return textResult("no jobs")
	}
	var b strings.Builder
	for i, st := range list {
		if i >= 30 {
			break
		}
		state := "running"
		if !st.Running && st.ExitCode != nil {
			state = fmt.Sprintf("exit %d", *st.ExitCode)
		}
		cmd := st.Command
		if len(cmd) > 100 {
			cmd = cmd[:100] + "…"
		}
		fmt.Fprintf(&b, "%s · %s · %s · %s\n", st.ID, state, st.Started.Format("02 Jan 15:04"), cmd)
	}
	return textResult(b.String())
}

// filePath classifies a path and asks when needed.
func (s *Server) filePath(ctx context.Context, start time.Time, tool, path, what string, extra string) (string, error) {
	abs, tier, why := classifyPath(path, s.cwd(), s.cfg.Get())
	switch tier {
	case TierRefused:
		s.audit.Log(AuditEntry{Tool: tool, Tier: tier, Decision: "refused", What: abs})
		return "", errors.New(why)
	case TierAsk:
		body := what + "\n" + abs
		if extra != "" {
			body += "\n\n" + extra
		}
		if err := s.approve(ctx, start, 10*time.Second, tool, ApprovalRequest{Kind: "FILES", Tier: TierAsk, Title: what, Body: body}); err != nil {
			return "", err
		}
	default:
		s.audit.Log(AuditEntry{Tool: tool, Tier: tier, Decision: "free", What: abs})
	}
	return abs, nil
}

func (s *Server) toolListDir(ctx context.Context, a args, start time.Time) toolResult {
	p := a.str("path")
	if p == "" {
		p = s.cwd()
	}
	abs, err := s.filePath(ctx, start, "list_dir", p, "Show folder contents?", "")
	if err != nil {
		return errResult("%v", err)
	}
	ents, err := os.ReadDir(abs)
	if err != nil {
		return errResult("%v", err)
	}
	cfg := s.cfg.Get()
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%d)\n", shortHome(abs), len(ents))
	details := a.bool("details")
	for i, e := range ents {
		if i >= 300 {
			fmt.Fprintf(&b, "… %d more\n", len(ents)-300)
			break
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		mark := ""
		if blockedBy(filepath.Join(abs, e.Name()), cfg.Blocked) != "" {
			mark = "  [blocked]"
		}
		switch {
		case e.IsDir():
			fmt.Fprintf(&b, "%s/%s\n", e.Name(), mark)
		case info.Mode()&os.ModeSymlink != 0:
			t, _ := os.Readlink(filepath.Join(abs, e.Name()))
			fmt.Fprintf(&b, "%s -> %s%s\n", e.Name(), t, mark)
		default:
			if details {
				fmt.Fprintf(&b, "%s  %s  %s%s\n", e.Name(), humanSize(info.Size()), info.ModTime().Format("2006-01-02 15:04"), mark)
			} else {
				fmt.Fprintf(&b, "%s %s%s\n", e.Name(), humanSize(info.Size()), mark)
			}
		}
	}
	return textResult(b.String())
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

var imageTypes = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp", ".gif": "image/gif"}

func (s *Server) toolReadFile(ctx context.Context, a args, start time.Time) toolResult {
	abs, err := s.filePath(ctx, start, "read_file", a.str("path"), "Let Claude read this file?", "")
	if err != nil {
		return errResult("%v", err)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return errResult("%v", err)
	}
	if st.IsDir() {
		return errResult("%s is a folder — use list_dir", abs)
	}
	if mt, ok := imageTypes[strings.ToLower(filepath.Ext(abs))]; ok {
		if st.Size() > 4<<20 {
			return errResult("image larger than 4 MB — shrink it first (e.g. with ImageMagick)")
		}
		b, err := os.ReadFile(abs)
		if err != nil {
			return errResult("%v", err)
		}
		return toolResult{Content: []toolContent{{"type": "image", "data": base64.StdEncoding.EncodeToString(b), "mimeType": mt},
			{"type": "text", "text": fmt.Sprintf("%s (%s)", abs, humanSize(st.Size()))}}}
	}
	f, err := os.Open(abs)
	if err != nil {
		return errResult("%v", err)
	}
	defer f.Close()
	maxc := max(1000, min(a.int("max_chars", 12000), 120000))
	if line := a.int("line", 0); line > 0 || a.int("lines", 0) > 0 {
		return readLines(f, abs, max(1, line), a.int("lines", 200), maxc)
	}
	off := int64(max(0, a.int("offset", 0)))
	buf := make([]byte, maxc)
	n, _ := f.ReadAt(buf, off)
	buf = buf[:n]
	if bytes.IndexByte(buf[:min(len(buf), 8192)], 0) >= 0 {
		sum, size, _ := sha256File(abs)
		return textResult(fmt.Sprintf("%s is a binary file (%s, sha256 %s). Use export_file to put it in Downloads, or run a tool on it.", abs, humanSize(size), sum))
	}
	next := off + int64(n)
	head := fmt.Sprintf("%s · %s", shortHome(abs), humanSize(st.Size()))
	if off > 0 || next < st.Size() {
		head += fmt.Sprintf(" · bytes %d–%d", off, next)
	}
	if next < st.Size() {
		head += fmt.Sprintf(" · more: offset %d", next)
	}
	return textResult(head + "\n" + string(buf))
}

func (s *Server) toolWriteFile(ctx context.Context, a args, start time.Time) toolResult {
	content := a.str("content")
	if len(content) > 4<<20 {
		return errResult("content larger than 4 MB")
	}
	mode := a.str("mode")
	if mode == "" {
		mode = "overwrite"
	}
	preview := content
	if len(preview) > 600 {
		preview = preview[:600] + "\n…"
	}
	what := fmt.Sprintf("Write file (%s, %s)?", mode, humanSize(int64(len(content))))
	if a.bool("executable") {
		what = fmt.Sprintf("Write EXECUTABLE file (%s, %s)?", mode, humanSize(int64(len(content))))
	}
	abs, err := s.filePath(ctx, start, "write_file", a.str("path"), what, "Start of the content:\n"+preview)
	if err != nil {
		return errResult("%v", err)
	}
	if st, err := os.Stat(abs); err == nil && st.IsDir() {
		return errResult("%s is a folder", abs)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return errResult("%v", err)
	}
	perm := os.FileMode(0o600)
	if a.bool("executable") {
		perm = 0o700
	}
	switch mode {
	case "append":
		f, err := os.OpenFile(abs, os.O_CREATE|os.O_APPEND|os.O_WRONLY, perm)
		if err != nil {
			return errResult("%v", err)
		}
		_, err = f.WriteString(content)
		f.Close()
		if err != nil {
			return errResult("%v", err)
		}
	case "create":
		f, err := os.OpenFile(abs, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err != nil {
			return errResult("%v", err)
		}
		_, err = f.WriteString(content)
		f.Close()
		if err != nil {
			return errResult("%v", err)
		}
	default:
		if st, err := os.Stat(abs); err == nil {
			perm = st.Mode().Perm()
			if a.bool("executable") {
				perm |= 0o700
			}
		}
		tmp := abs + ".pt-tmp"
		if err := os.WriteFile(tmp, []byte(content), perm); err != nil {
			return errResult("%v", err)
		}
		if err := os.Rename(tmp, abs); err != nil {
			os.Remove(tmp)
			return errResult("%v", err)
		}
	}
	if a.bool("executable") {
		os.Chmod(abs, 0o700)
	}
	return textResult(fmt.Sprintf("wrote %s (%s, %s)", abs, humanSize(int64(len(content))), mode))
}

func (s *Server) toolEditFile(ctx context.Context, a args, start time.Time) toolResult {
	old, nw := a.str("old_text"), a.str("new_text")
	if old == "" {
		return errResult("old_text is empty")
	}
	// classify first without asking, so we can show the change in the approval
	abs, tier, why := classifyPath(a.str("path"), s.cwd(), s.cfg.Get())
	if tier == TierRefused {
		return errResult("%s", why)
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return errResult("%v", err)
	}
	n := strings.Count(string(b), old)
	if n == 0 {
		return errResult("old_text not found in %s", abs)
	}
	if n > 1 && !a.bool("replace_all") {
		return errResult("old_text appears %d times — add more context or set replace_all", n)
	}
	clip := func(s string) string {
		if len(s) > 400 {
			return s[:400] + "…"
		}
		return s
	}
	if _, err := s.filePath(ctx, start, "edit_file", abs, "Edit file?", fmt.Sprintf("Replace (%dx):\n%s\n\nwith:\n%s", n, clip(old), clip(nw))); err != nil {
		return errResult("%v", err)
	}
	out := strings.Replace(string(b), old, nw, -1)
	if !a.bool("replace_all") {
		out = strings.Replace(string(b), old, nw, 1)
	}
	st, _ := os.Stat(abs)
	tmp := abs + ".pt-tmp"
	if err := os.WriteFile(tmp, []byte(out), st.Mode().Perm()); err != nil {
		return errResult("%v", err)
	}
	if err := os.Rename(tmp, abs); err != nil {
		os.Remove(tmp)
		return errResult("%v", err)
	}
	return textResult(fmt.Sprintf("edited %s (%d replacement(s))", abs, map[bool]int{true: n, false: 1}[a.bool("replace_all")]))
}

func (s *Server) toolAppList(ctx context.Context, a args) toolResult {
	apps, err := listApps(ctx, s.cfg.Get(), a.bool("system"))
	if err != nil {
		return errResult("could not list apps (Shizuku running?): %v", err)
	}
	f := strings.ToLower(a.str("filter"))
	var b strings.Builder
	n := 0
	for _, e := range apps {
		if f != "" && !strings.Contains(strings.ToLower(e.Package), f) {
			continue
		}
		n++
		fmt.Fprintf(&b, "%s  %s\n", e.Package, e.VersionCode)
	}
	return textResult(fmt.Sprintf("%d apps\n%s", n, b.String()))
}

func lastLines(s string, n int) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}

// Settings that switch off Android's own protection are never changed.
var rishRefused = []string{"package_verifier", "verifier_verify_adb_installs", "verify_adb", "upload_apk_enable", "auto_blocker", "autoblocker",
	"phone-terminal", "termux-notification"}

func (s *Server) toolRish(ctx context.Context, a args, start time.Time) toolResult {
	cfg := s.cfg.Get()
	if cfg.RishRun == "off" {
		return errResult("ADB commands are turned off in the settings app")
	}
	cmd := strings.TrimSpace(a.str("command"))
	if cmd == "" || len(cmd) > 4000 {
		return errResult("empty or too long command")
	}
	low := strings.ToLower(cmd)
	for _, r := range rishRefused {
		if strings.Contains(low, r) {
			return errResult("refused: commands touching %q are blocked (Play Protect / Auto Blocker / this connector's approvals)", r)
		}
	}
	timeout := max(5, min(a.int("timeout_seconds", cfg.RunTimeout), cfg.MaxRunTimeout))
	if ok, msg := shizukuStatus(ctx, cfg); !ok {
		return errResult("%s", msg)
	}
	note := ""
	body := fmt.Sprintf("%s\n\nRuns with ADB rights (can change settings, apps and tap the screen)\nTime limit: %ds%s", cmd, timeout, note)
	if err := s.approve(ctx, start, time.Duration(timeout)*time.Second, "rish_run", ApprovalRequest{Kind: "ADB", Tier: TierAlways, Title: "Run with ADB rights?", Body: body}); err != nil {
		return errResult("not run: %v", err)
	}
	s.execLock.RLock()
	r := rishRun(ctx, cfg, cmd, time.Duration(timeout)*time.Second)
	s.execLock.RUnlock()
	s.audit.Log(AuditEntry{Tool: "rish_run", Tier: TierAlways, Decision: "ran", What: cmd, Exit: &r.ExitCode})
	return textResult(s.clipRun(r, Decision{Tier: TierAlways, Cwd: "ADB shell"}))
}

func (s *Server) toolStatus(ctx context.Context, verbose bool) toolResult {
	cfg := s.cfg.Get()
	_, sh := shizukuStatus(ctx, cfg)
	running := 0
	for _, j := range s.jobs.List() {
		if j.Running {
			running++
		}
	}
	free := append([]string(nil), cfg.FreeCommandList...)
	sort.Strings(free)
	var b strings.Builder
	fmt.Fprintf(&b, "Phone Terminal %s · up %s · cwd %s · free folder %s\n", version, time.Since(startTime).Round(time.Second), shortHome(s.cwd()), strings.Join(shortHomes(cfg.FreeRoots), ", "))
	fmt.Fprintf(&b, "allowed: %s\n", strings.Join(free, " "))
	if verbose {
		fmt.Fprintf(&b, "blocked: %s\n", strings.Join(shortHomes(cfg.Blocked), ", "))
		fmt.Fprintf(&b, "Shizuku commands %s · approval timeout %ds · command limit %ds\n", cfg.RishRun, cfg.ApprovalSeconds, cfg.RunTimeout)
	} else {
		fmt.Fprintf(&b, "%d blocked paths (verbose lists them)\n", len(cfg.Blocked))
	}
	fmt.Fprintf(&b, "%s · jobs running: %d\n", sh, running)
	return textResult(b.String())
}
