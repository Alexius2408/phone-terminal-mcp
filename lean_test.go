package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestApplyHunks(t *testing.T) {
	src := "a\nb\nc\nd\ne\nf\ng\n"
	// stale line numbers (says line 10) still apply at the right place
	p := "--- a/x\n+++ b/x\n@@ -10,3 +10,3 @@\n c\n-d\n+D\n e\n@@ -6,2 +6,3 @@\n f\n+f2\n g\n"
	hs, err := parsePatch(p)
	if err != nil {
		t.Fatal(err)
	}
	out, err := applyHunks(src, hs)
	if err != nil || out != "a\nb\nc\nD\ne\nf\nf2\ng\n" {
		t.Fatalf("%q %v", out, err)
	}
	if _, err := applyHunks(src, []hunk{{oldStart: 1, old: []string{"zz"}, new: []string{"y"}}}); err == nil {
		t.Fatal("missing context applied")
	}
	if _, err := parsePatch("hello\n"); err == nil {
		t.Fatal("garbage accepted")
	}
	// insert into an empty file
	hs, _ = parsePatch("@@ -0,0 +1,2 @@\n+x\n+y\n")
	if out, _ := applyHunks("", hs); out != "x\ny\n" {
		t.Fatalf("%q", out)
	}
}

func TestLeanTools(t *testing.T) {
	srv, ts, h := newTestServer(t, "")
	ws := filepath.Join(h, "claude")
	var big strings.Builder
	for i := 0; i < 3000; i++ {
		big.WriteString("line " + strings.Repeat("x", 10) + "\n")
	}
	os.WriteFile(filepath.Join(ws, "big.txt"), []byte(big.String()), 0o600)
	os.WriteFile(filepath.Join(ws, "code.go"), []byte("package x\n\nfunc a() {}\n"), 0o600)

	out, _ := toolText(t, ts, "read_file", map[string]any{"path": "~/claude/big.txt"})
	if len(out) > 12500 || !strings.Contains(out, "more: offset") {
		t.Fatalf("read_file default too big: %d", len(out))
	}
	out, _ = toolText(t, ts, "read_file", map[string]any{"path": "~/claude/big.txt", "line": 2999, "lines": 5})
	if !strings.Contains(out, "lines 2999–3000") {
		t.Fatalf("lines: %s", out)
	}
	// run output is cut and saved
	out, isErr := toolText(t, ts, "run", map[string]any{"command": "cat big.txt"})
	if isErr || len(out) > 7000 || !strings.Contains(out, "~/claude/.tmp/") {
		t.Fatalf("run clip: %v %d %s", isErr, len(out), out[:200])
	}
	ents, _ := os.ReadDir(filepath.Join(ws, ".tmp"))
	if len(ents) != 1 {
		t.Fatalf("saved outputs: %d", len(ents))
	}
	// older than an hour → deleted
	old := filepath.Join(ws, ".tmp", "00000000-000000-old.log")
	os.WriteFile(old, []byte("x"), 0o600)
	os.Chtimes(old, time.Now().Add(-2*time.Hour), time.Now().Add(-2*time.Hour))
	srv.cleanTmp()
	if _, err := os.Stat(old); err == nil {
		t.Fatal("old temp file kept")
	}
	// apply_patch inside ~/claude is free
	out, isErr = toolText(t, ts, "apply_patch", map[string]any{"path": "~/claude/code.go", "patch": "@@ -3 +3 @@\n-func a() {}\n+func a() { b() }\n"})
	if isErr {
		t.Fatal(out)
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "code.go")); string(b) != "package x\n\nfunc a() { b() }\n" {
		t.Fatalf("%q", b)
	}
	// outside ~/claude it asks (nobody answers → not changed)
	os.MkdirAll(filepath.Join(h, "src"), 0o700)
	os.WriteFile(filepath.Join(h, "src/c.go"), []byte("a\n"), 0o600)
	if _, isErr = toolText(t, ts, "apply_patch", map[string]any{"path": "~/src/c.go", "patch": "@@ -1 +1 @@\n-a\n+b\n"}); !isErr {
		t.Fatal("patch outside ~/claude without approval")
	}
	// short status
	out, _ = toolText(t, ts, "status", nil)
	if len(out) > 900 || !strings.Contains(out, "verbose lists them") {
		t.Fatalf("status %d: %s", len(out), out)
	}
}
