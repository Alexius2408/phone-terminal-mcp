package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef"

func newTestServer(t *testing.T, answer string) (*Server, *httptest.Server, string) {
	h, _ := testEnv(t)
	os.WriteFile(envFilePath(), []byte(`PT_TOKEN="`+testToken+`"`+"\n"+`PT_APPROVAL_SECONDS="20"`+"\n"), 0o600)
	s := NewServer(NewConfigStore(envFilePath()), stateDir())
	s.approver.notify = func(args []string) error {
		if answer == "" {
			return nil // nobody answers
		}
		for i, a := range args {
			if a == "--button1-action" {
				f := strings.Fields(args[i+1])[1:] // HOME=… exe approve id nonce
				go func() {
					time.Sleep(100 * time.Millisecond)
					if err := approveCLI(filepath.Join(stateDir(), "approvals"), f[2], f[3], answer); err != nil {
						t.Error(err)
					}
				}()
			}
		}
		return nil
	}
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	return s, ts, h
}

func call(t *testing.T, ts *httptest.Server, token, method string, params any) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequest("POST", ts.URL+"/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func toolText(t *testing.T, ts *httptest.Server, name string, a map[string]any) (string, bool) {
	t.Helper()
	code, out := call(t, ts, testToken, "tools/call", map[string]any{"name": name, "arguments": a})
	if code != 200 {
		t.Fatalf("HTTP %d", code)
	}
	res := out["result"].(map[string]any)
	isErr, _ := res["isError"].(bool)
	var b strings.Builder
	for _, c := range res["content"].([]any) {
		if s, ok := c.(map[string]any)["text"].(string); ok {
			b.WriteString(s)
		}
	}
	return b.String(), isErr
}

func TestAuth(t *testing.T) {
	_, ts, _ := newTestServer(t, "allow")
	if code, _ := call(t, ts, "", "tools/list", nil); code != 401 {
		t.Errorf("no token: %d", code)
	}
	if code, _ := call(t, ts, "wrong", "tools/list", nil); code != 401 {
		t.Errorf("wrong token: %d", code)
	}
	code, out := call(t, ts, testToken, "initialize", map[string]any{"protocolVersion": "2025-06-18"})
	if code != 200 || out["result"].(map[string]any)["protocolVersion"] != "2025-06-18" {
		t.Errorf("initialize: %d %v", code, out)
	}
	_, out = call(t, ts, testToken, "tools/list", nil)
	if n := len(out["result"].(map[string]any)["tools"].([]any)); n != 16 {
		t.Errorf("%d tools, want 16", n)
	}
}

func TestRunFreeAskDeny(t *testing.T) {
	_, ts, h := newTestServer(t, "allow")
	out, isErr := toolText(t, ts, "run", map[string]any{"command": "pwd"})
	if isErr || !strings.Contains(out, filepath.Join(h, "claude")) || !strings.Contains(out, "· free ·") {
		t.Fatalf("pwd: %v %s", isErr, out)
	}
	out, _ = toolText(t, ts, "run", map[string]any{"command": "cd proj"})
	if !strings.Contains(out, "proj") {
		t.Fatal(out)
	}
	out, _ = toolText(t, ts, "run", map[string]any{"command": "pwd"})
	if !strings.Contains(out, filepath.Join(h, "claude", "proj")) {
		t.Fatalf("cd not remembered: %s", out)
	}
	out, isErr = toolText(t, ts, "run", map[string]any{"command": "echo hi | tr a-z A-Z"})
	if isErr || !strings.Contains(out, "HI") || !strings.Contains(out, "· ask ·") {
		t.Fatalf("approved pipe: %v %s", isErr, out)
	}
	out, isErr = toolText(t, ts, "run", map[string]any{"command": "cat ~/.config/example-mcp/env"})
	if !isErr || strings.Contains(out, "supersecret") {
		t.Fatalf("secret: %s", out)
	}

	_, ts2, _ := newTestServer(t, "deny")
	// touch is free inside ~/claude since 1.0.3, so use a command that always asks.
	out, isErr = toolText(t, ts2, "run", map[string]any{"command": "rm -f x"})
	if !isErr || !strings.Contains(out, "Cancel") {
		t.Fatalf("deny: %s", out)
	}
}

func TestSecretsRedacted(t *testing.T) {
	_, ts, h := newTestServer(t, "allow")
	// an approved command that prints a secret still gets it masked
	os.WriteFile(filepath.Join(h, "src/x/copy"), []byte("supersecretvalue123456"), 0o600)
	out, _ := toolText(t, ts, "run", map[string]any{"command": "cat " + filepath.Join(h, "src/x/copy")})
	if strings.Contains(out, "supersecretvalue123456") || !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("not redacted: %s", out)
	}
	// and the child does not get the server token
	out, _ = toolText(t, ts, "run", map[string]any{"command": "env | grep -c PT_TOKEN || true"})
	if !strings.Contains(out, "0") {
		t.Fatalf("token leaked into env: %s", out)
	}
}

func TestFilesAndJobs(t *testing.T) {
	_, ts, h := newTestServer(t, "")
	out, isErr := toolText(t, ts, "write_file", map[string]any{"path": "~/claude/a/b.txt", "content": "hello\n"})
	if isErr {
		t.Fatal(out)
	}
	out, isErr = toolText(t, ts, "read_file", map[string]any{"path": "a/b.txt"})
	if isErr || !strings.Contains(out, "hello") {
		t.Fatal(out)
	}
	out, isErr = toolText(t, ts, "edit_file", map[string]any{"path": "a/b.txt", "old_text": "hello", "new_text": "bye"})
	if isErr {
		t.Fatal(out)
	}
	if b, _ := os.ReadFile(filepath.Join(h, "claude/a/b.txt")); string(b) != "bye\n" {
		t.Fatalf("edit: %q", b)
	}
	// outside the workspace nobody answers → times out (short config) → refused
	out, isErr = toolText(t, ts, "write_file", map[string]any{"path": "~/src/x/evil", "content": "x"})
	if !isErr {
		t.Fatalf("outside write without approval: %s", out)
	}
	if _, err := os.Stat(filepath.Join(h, "src/x/evil")); err == nil {
		t.Fatal("file written without approval")
	}
	out, isErr = toolText(t, ts, "read_file", map[string]any{"path": "~/.config/example-mcp/env"})
	if !isErr || strings.Contains(out, "supersecret") {
		t.Fatal(out)
	}
	// free background job
	out, isErr = toolText(t, ts, "job_start", map[string]any{"command": "echo jobdone"})
	if isErr {
		t.Fatal(out)
	}
	id := strings.Fields(strings.TrimPrefix(out, "started job "))[0]
	out, _ = toolText(t, ts, "job_output", map[string]any{"id": id, "wait_seconds": 20})
	if !strings.Contains(out, "jobdone") || !strings.Contains(out, "exit 0") {
		t.Fatalf("job: %s", out)
	}
	if out, _ = toolText(t, ts, "job_output", map[string]any{"id": id}); !strings.Contains(out, "no new output") {
		t.Fatalf("job re-read: %s", out)
	}
	if out, _ = toolText(t, ts, "job_output", map[string]any{"id": id, "offset": 0}); !strings.Contains(out, "jobdone") {
		t.Fatalf("job offset: %s", out)
	}
}

func TestApprovalBusyAndRateLimit(t *testing.T) {
	s, _, _ := newTestServer(t, "allow")
	for i := 0; i < 6; i++ {
		s.approver.rateLimited(6)
	}
	if !s.approver.rateLimited(6) {
		t.Fatal("rate limit not reached")
	}
	if err := approveCLI(filepath.Join(stateDir(), "approvals"), "000000000000", strings.Repeat("a", 32), "allow"); err == nil {
		t.Fatal("approve without pending request accepted")
	}
}

// ---- signed JAR check ------------------------------------------------------------

func b64sha256(b []byte) string {
	s := sha256.Sum256(b)
	return base64.StdEncoding.EncodeToString(s[:])
}

func zipFiles(files map[string][]byte) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range []string{"META-INF/MANIFEST.MF", "META-INF/S.SF", "META-INF/S.RSA", "entry.json"} {
		w, _ := zw.Create(n)
		w.Write(files[n])
	}
	zw.Close()
	return buf.Bytes()
}

func makeSignedJar(t *testing.T, dir string, entry []byte, attrs bool) (map[string][]byte, string) {
	t.Helper()
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl not installed")
	}
	key, crt := filepath.Join(dir, "k.pem"), filepath.Join(dir, "c.pem")
	if out, err := exec.Command("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-keyout", key, "-out", crt, "-days", "1", "-subj", "/CN=test").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	manifest := []byte("Manifest-Version: 1.0\r\nCreated-By: test\r\n\r\nName: entry.json\r\nSHA-256-Digest: " + b64sha256(entry) + "\r\n\r\n")
	sf := []byte("Signature-Version: 1.0\r\nSHA-256-Digest-Manifest: " + b64sha256(manifest) + "\r\nCreated-By: test\r\n\r\n")
	sfPath, sig := filepath.Join(dir, "S.SF"), filepath.Join(dir, "S.RSA")
	os.WriteFile(sfPath, sf, 0o600)
	a := []string{"smime", "-sign", "-binary", "-md", "sha256", "-outform", "DER", "-in", sfPath, "-signer", crt, "-inkey", key, "-out", sig}
	if !attrs {
		a = append(a, "-noattr")
	}
	if out, err := exec.Command("openssl", a...).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	der, _ := exec.Command("openssl", "x509", "-in", crt, "-outform", "DER").Output()
	fp := sha256.Sum256(der)
	sigb, _ := os.ReadFile(sig)
	return map[string][]byte{"META-INF/MANIFEST.MF": manifest, "META-INF/S.SF": sf, "META-INF/S.RSA": sigb, "entry.json": entry}, hex.EncodeToString(fp[:])
}
