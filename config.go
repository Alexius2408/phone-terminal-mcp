package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Default lists. Every user-visible value can be changed in the env file
// (and so in the settings app).
const (
	defaultFreeCommands = "cd,mkdir,touch,ls,pwd,cat,head,tail,wc,grep,find,du,df,stat,file,tree,which,realpath,sha256sum,diff,sort,echo,date,uname,uptime,git,sv,pkg"
	defaultFreeRoots    = "~/claude"
	defaultBlocked      = "~/.config/*/env,~/.config/*/env.*,~/.config/*/*.env," +
		"~/.local/state/*-gate,~/.local/state/mcp-auth-proxy,~/.local/state/*funnel,~/.local/state/funnelproxy," +
		"~/.local/state/phone-terminal,~/.local/state/mcp-settings,~/.config/mcp-settings,~/.config/amcp," +
		"~/.termux,~/.ssh,~/.gnupg,~/.netrc,~/.git-credentials"
)

type Config struct {
	Token            string
	Addr             string
	LogLevel         string
	FreeCommands     map[string]bool
	FreeCommandList  []string
	FreeRoots        []string
	Blocked          []string
	RunTimeout       int
	MaxRunTimeout    int
	ApprovalSeconds  int
	MaxAsksPerMinute int
	Rish             string
	RishRun          string // ask|off
	FetchMaxMB       int
	Workspace        string
	OutputChars      int
}

type ConfigStore struct {
	mu      sync.RWMutex
	path    string
	modTime time.Time
	size    int64
	cfg     *Config
}

func home() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	return "/data/data/com.termux/files/home"
}

func expandHome(p string) string {
	p = strings.TrimSpace(p)
	if p == "~" {
		return home()
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home(), p[2:])
	}
	if strings.HasPrefix(p, "$HOME/") {
		return filepath.Join(home(), p[6:])
	}
	return p
}

func envFilePath() string {
	if p := os.Getenv("PT_ENV_FILE"); p != "" {
		return expandHome(p)
	}
	return filepath.Join(home(), ".config", "phone-terminal-mcp", "env")
}

func stateDir() string {
	if p := os.Getenv("PT_STATE_DIR"); p != "" {
		return expandHome(p)
	}
	return filepath.Join(home(), ".local", "state", "phone-terminal-mcp")
}

// parseEnvFile reads KEY="value" / KEY=value lines.
func parseEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		i := strings.IndexByte(line, '=')
		if i <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:i])
		v := strings.TrimSpace(line[i+1:])
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out, sc.Err()
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' }) {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func buildConfig(file map[string]string) *Config {
	get := func(k, def string) string {
		if v, ok := file[k]; ok {
			return v
		}
		if v, ok := os.LookupEnv(k); ok {
			return v
		}
		return def
	}
	geti := func(k string, def, min, max int) int {
		v, err := strconv.Atoi(strings.TrimSpace(get(k, "")))
		if err != nil {
			return def
		}
		if v < min {
			v = min
		}
		if v > max {
			v = max
		}
		return v
	}
	mode := func(k string) string {
		if strings.EqualFold(strings.TrimSpace(get(k, "ask")), "off") {
			return "off"
		}
		return "ask"
	}
	c := &Config{
		Token:            get("PT_TOKEN", ""),
		Addr:             get("PT_ADDR", "127.0.0.1:8086"),
		LogLevel:         get("PT_LOG_LEVEL", "info"),
		RunTimeout:       geti("PT_RUN_TIMEOUT", 60, 5, 100),
		ApprovalSeconds:  geti("PT_APPROVAL_SECONDS", 120, 20, 150),
		MaxAsksPerMinute: geti("PT_MAX_ASKS_PER_MINUTE", 6, 1, 30),
		Rish:             expandHome(get("PT_RISH", "~/bin/rish")),
		RishRun:          mode("PT_RISH_RUN"),
		Workspace:        expandHome(get("PT_WORKSPACE", "~/claude")),
	}
	c.MaxRunTimeout = 100
	c.OutputChars = geti("PT_OUTPUT_CHARS", 6000, 1000, 100000)
	c.FreeCommands = map[string]bool{}
	for _, n := range splitList(get("PT_FREE_COMMANDS", defaultFreeCommands)) {
		c.FreeCommands[n] = true
		c.FreeCommandList = append(c.FreeCommandList, n)
	}
	for _, r := range splitList(get("PT_FREE_ROOTS", defaultFreeRoots)) {
		c.FreeRoots = append(c.FreeRoots, cleanAbs(expandHome(r)))
	}
	// Blocked paths: the built-in defaults always apply; the setting adds more.
	seen := map[string]bool{}
	for _, b := range append(splitList(defaultBlocked), splitList(get("PT_BLOCKED_PATHS", ""))...) {
		b = cleanAbs(expandHome(b))
		if !seen[b] {
			seen[b] = true
			c.Blocked = append(c.Blocked, b)
		}
	}
	return c
}

func cleanAbs(p string) string {
	if p == "" {
		return p
	}
	if !filepath.IsAbs(p) {
		if a, err := filepath.Abs(p); err == nil {
			p = a
		}
	}
	return filepath.Clean(p)
}

func NewConfigStore(path string) *ConfigStore {
	return &ConfigStore{path: path}
}

// Get returns the current config, re-reading the env file when it changed.
func (s *ConfigStore) Get() *Config {
	st, err := os.Stat(s.path)
	s.mu.RLock()
	cur := s.cfg
	same := cur != nil && err == nil && st.ModTime().Equal(s.modTime) && st.Size() == s.size
	missingSame := cur != nil && err != nil && s.modTime.IsZero()
	s.mu.RUnlock()
	if same || missingSame {
		return cur
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	file := map[string]string{}
	if err == nil {
		if m, perr := parseEnvFile(s.path); perr == nil {
			file = m
		} else if s.cfg != nil {
			return s.cfg
		}
		s.modTime, s.size = st.ModTime(), st.Size()
	} else {
		s.modTime, s.size = time.Time{}, 0
	}
	c := buildConfig(file)
	if s.cfg != nil && s.cfg.Token != "" && c.Token == "" {
		// never fall back to an empty token on a half-written file
		c.Token = s.cfg.Token
	}
	s.cfg = c
	return c
}

func (c *Config) validate() error {
	if len(c.Token) < 32 {
		return fmt.Errorf("PT_TOKEN missing or shorter than 32 characters (run: phone-terminal new-token)")
	}
	host := c.Addr
	if i := strings.LastIndex(host, ":"); i >= 0 {
		host = host[:i]
	}
	if host != "127.0.0.1" && host != "localhost" && host != "[::1]" {
		return fmt.Errorf("PT_ADDR must be on 127.0.0.1 (got %s)", c.Addr)
	}
	return nil
}
