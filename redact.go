package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Redactor replaces secret values from the connectors' env files in any text
// sent back to Claude. It is a second line of defence only (it can't catch a
// secret that was base64-encoded or cut in two).
type Redactor struct {
	mu      sync.RWMutex
	secrets []string
	loaded  time.Time
}

var reSecretKey = regexp.MustCompile(`(?i)(TOKEN|PASSWORD|PASSWD|SECRET|AUTHKEY|API_?KEY|PRIVATE_?KEY|_KEY$)`)

func (r *Redactor) reload(extra ...string) {
	set := map[string]bool{}
	files, _ := filepath.Glob(filepath.Join(home(), ".config", "*", "env"))
	files = append(files, envFilePath())
	for _, f := range files {
		m, err := parseEnvFile(f)
		if err != nil {
			continue
		}
		for k, v := range m {
			if reSecretKey.MatchString(k) && len(v) >= 8 {
				set[v] = true
			}
		}
	}
	for _, e := range extra {
		if len(e) >= 8 {
			set[e] = true
		}
	}
	list := make([]string, 0, len(set))
	for s := range set {
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool { return len(list[i]) > len(list[j]) })
	r.mu.Lock()
	r.secrets, r.loaded = list, time.Now()
	r.mu.Unlock()
}

func (r *Redactor) Redact(s string) string {
	r.mu.RLock()
	stale := time.Since(r.loaded) > time.Minute
	r.mu.RUnlock()
	if stale {
		r.reload()
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, sec := range r.secrets {
		if strings.Contains(s, sec) {
			s = strings.ReplaceAll(s, sec, "[REDACTED]")
		}
	}
	return s
}

// ---- audit log ------------------------------------------------------------------

type Audit struct {
	mu   sync.Mutex
	path string
	red  *Redactor
}

type AuditEntry struct {
	Time     string `json:"time"`
	Tool     string `json:"tool"`
	Tier     Tier   `json:"tier,omitempty"`
	Decision string `json:"decision"`
	What     string `json:"what,omitempty"`
	Exit     *int   `json:"exit,omitempty"`
	Millis   int64  `json:"ms,omitempty"`
}

func (a *Audit) Log(e AuditEntry) {
	e.Time = time.Now().Format(time.RFC3339)
	if len(e.What) > 600 {
		e.What = e.What[:600] + "…"
	}
	e.What = a.red.Redact(e.What)
	b, _ := json.Marshal(e)
	a.mu.Lock()
	defer a.mu.Unlock()
	f, err := os.OpenFile(a.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(append(b, '\n'))
}

func readAuditTail(path string, n int) []AuditEntry {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	var out []AuditEntry
	for _, l := range lines {
		var e AuditEntry
		if json.Unmarshal([]byte(l), &e) == nil {
			out = append(out, e)
		}
	}
	return out
}
