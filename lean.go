package main

// Token savers: short replies, cut long output (full text saved to a file in
// Claude's folder), read files by lines, and apply_patch.

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func shortHome(p string) string {
	h := home()
	if p == h {
		return "~"
	}
	if strings.HasPrefix(p, h+"/") {
		return "~/" + p[len(h)+1:]
	}
	return p
}

func shortHomes(l []string) []string {
	out := make([]string, len(l))
	for i, p := range l {
		out[i] = shortHome(p)
	}
	return out
}

// clipText keeps the start and (mostly) the end of long output. If it cuts,
// the whole (redacted) text goes to the temp folder ~/claude/.tmp, where it is
// deleted automatically after an hour.
func (s *Server) clipText(text, name string, limit int) string {
	if len(text) <= limit {
		return text
	}
	dir := s.tmpDir()
	os.MkdirAll(dir, 0o700)
	s.cleanTmp()
	file := filepath.Join(dir, name+".log")
	saved := ""
	if os.WriteFile(file, []byte(s.red.Redact(text)), 0o600) == nil {
		saved = " · full output for 1 h: " + shortHome(file) + " (read_file line/lines or grep)"
	}
	head, tail := limit/4, limit-limit/4
	h := text[:head]
	if i := strings.LastIndexByte(h, '\n'); i > head/2 {
		h = h[:i+1]
	}
	t := text[len(text)-tail:]
	if i := strings.IndexByte(t, '\n'); i >= 0 && i < tail/2 {
		t = t[i+1:]
	}
	return fmt.Sprintf("%s\n… [%s cut%s] …\n%s", h, humanSize(int64(len(text)-len(h)-len(t))), saved, t)
}

const tmpKeep = time.Hour

func (s *Server) tmpDir() string { return filepath.Join(s.cfg.Get().Workspace, ".tmp") }

// cleanTmp deletes saved outputs older than an hour (and keeps at most 20).
func (s *Server) cleanTmp() {
	dir := s.tmpDir()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for i, e := range ents { // names start with a sortable time, oldest first
		info, err := e.Info()
		if err != nil || e.IsDir() {
			continue
		}
		if time.Since(info.ModTime()) > tmpKeep || len(ents)-i > 20 {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func outName(prefix string) string {
	return time.Now().Format("20060102-150405") + "-" + prefix + randHex(2)
}

func (s *Server) clipRun(r RunResult, d Decision) string {
	return s.clipText(formatRun(r, d), outName("run"), s.cfg.Get().OutputChars)
}

// readLines returns lines [line, line+n) of a text file.
func readLines(f *os.File, abs string, line, n, maxc int) toolResult {
	n = max(1, min(n, 5000))
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var b strings.Builder
	cur, last := 0, 0
	more := false
	for sc.Scan() {
		cur++
		if cur < line {
			continue
		}
		if cur >= line+n || b.Len()+len(sc.Text()) > maxc {
			more = true
			break
		}
		b.WriteString(sc.Text())
		b.WriteByte('\n')
		last = cur
	}
	if cur < line {
		return errResult("%s has only %d lines", shortHome(abs), cur)
	}
	head := fmt.Sprintf("%s · lines %d–%d", shortHome(abs), line, last)
	if more {
		head += fmt.Sprintf(" · more from line %d", last+1)
	}
	return textResult(head + "\n" + b.String())
}

// ---- apply_patch ----------------------------------------------------------------------

type hunk struct {
	oldStart int
	old, new []string
}

// parsePatch reads unified-diff hunks; ---/+++ headers are ignored.
func parsePatch(p string) ([]hunk, error) {
	var hs []hunk
	var cur *hunk
	lines := strings.Split(strings.ReplaceAll(p, "\r\n", "\n"), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "@@"):
			var a, b, c, d int
			if _, err := fmt.Sscanf(l, "@@ -%d,%d +%d,%d", &a, &b, &c, &d); err != nil {
				fmt.Sscanf(l, "@@ -%d", &a)
			}
			hs = append(hs, hunk{oldStart: a})
			cur = &hs[len(hs)-1]
		case strings.HasPrefix(l, "--- ") || strings.HasPrefix(l, "+++ ") || strings.HasPrefix(l, "diff ") || strings.HasPrefix(l, "\\ No newline"):
			if cur != nil && (strings.HasPrefix(l, "--- ") || strings.HasPrefix(l, "+++ ")) && len(cur.old)+len(cur.new) > 0 {
				return nil, fmt.Errorf("one file per apply_patch call")
			}
		case cur == nil:
			if strings.TrimSpace(l) != "" {
				return nil, fmt.Errorf("patch must start with an @@ hunk header")
			}
		case strings.HasPrefix(l, "+"):
			cur.new = append(cur.new, l[1:])
		case strings.HasPrefix(l, "-"):
			cur.old = append(cur.old, l[1:])
		case strings.HasPrefix(l, " "):
			cur.old = append(cur.old, l[1:])
			cur.new = append(cur.new, l[1:])
		case l == "":
			cur.old = append(cur.old, "")
			cur.new = append(cur.new, "")
		default:
			return nil, fmt.Errorf("bad patch line: %q", l)
		}
	}
	if len(hs) == 0 {
		return nil, fmt.Errorf("no @@ hunks in the patch")
	}
	return hs, nil
}

func matchAt(lines, block []string, i int) bool {
	if i < 0 || i+len(block) > len(lines) {
		return false
	}
	for k, l := range block {
		if lines[i+k] != l {
			return false
		}
	}
	return true
}

// applyHunks applies hunks in order; each is placed at the match nearest to
// its stated line (after earlier hunks), so stale line numbers still work.
func applyHunks(text string, hs []hunk) (string, error) {
	trail := strings.HasSuffix(text, "\n")
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if text == "" {
		lines = nil
	}
	shift, minPos := 0, 0
	for n, h := range hs {
		want := max(0, h.oldStart-1+shift)
		pos := -1
		if len(h.old) == 0 {
			pos = min(want, len(lines))
		} else {
			for d := 0; d <= len(lines); d++ {
				if want-d >= minPos && matchAt(lines, h.old, want-d) {
					pos = want - d
					break
				}
				if matchAt(lines, h.old, want+d) && want+d >= minPos {
					pos = want + d
					break
				}
			}
		}
		if pos < 0 {
			return "", fmt.Errorf("hunk %d: its context/removed lines were not found — re-read that part of the file", n+1)
		}
		out := append([]string{}, lines[:pos]...)
		out = append(out, h.new...)
		out = append(out, lines[pos+len(h.old):]...)
		lines = out
		shift += len(h.new) - len(h.old)
		minPos = pos + len(h.new)
	}
	res := strings.Join(lines, "\n")
	if trail || text == "" {
		res += "\n"
	}
	return res, nil
}

func (s *Server) toolApplyPatch(ctx context.Context, a args, start time.Time) toolResult {
	hs, err := parsePatch(a.str("patch"))
	if err != nil {
		return errResult("%v", err)
	}
	abs, tier, why := classifyPath(a.str("path"), s.cwd(), s.cfg.Get())
	if tier == TierRefused {
		return errResult("%s", why)
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return errResult("%v", err)
	}
	out, err := applyHunks(string(b), hs)
	if err != nil {
		return errResult("%v", err)
	}
	preview := a.str("patch")
	if len(preview) > 1500 {
		preview = preview[:1500] + "…"
	}
	if _, err := s.filePath(ctx, start, "apply_patch", abs, "Change file?", "Patch:\n"+preview); err != nil {
		return errResult("%v", err)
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
	return textResult(fmt.Sprintf("patched %s · %d hunk(s)", shortHome(abs), len(hs)))
}
