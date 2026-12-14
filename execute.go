package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var reSecretEnv = regexp.MustCompile(`(?i)(TOKEN|PASSWORD|PASSWD|SECRET|AUTHKEY|API_?KEY|PRIVATE_?KEY|_KEY$|^PT_)`)

func prefix() string {
	if p := os.Getenv("PREFIX"); p != "" {
		return p
	}
	return "/data/data/com.termux/files/usr"
}

// childEnv is the environment for commands Claude runs: the service's own
// environment without any secrets, plus the usual tool folders on PATH.
func childEnv(cwd string) []string {
	var out []string
	for _, kv := range os.Environ() {
		k := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			k = kv[:i]
		}
		if reSecretEnv.MatchString(k) || k == "PWD" || k == "OLDPWD" || k == "PATH" {
			continue
		}
		out = append(out, kv)
	}
	h := home()
	path := strings.Join([]string{
		filepath.Join(prefix(), "bin"), filepath.Join(h, "bin"), filepath.Join(h, ".local", "bin"),
		filepath.Join(h, "go", "bin"), filepath.Join(h, ".cargo", "bin"), "/system/bin", "/usr/bin", "/bin",
	}, ":")
	return append(out, "PATH="+path, "PWD="+cwd, "TERM=dumb", "PAGER=cat", "GIT_PAGER=cat",
		"GIT_TERMINAL_PROMPT=0", "DEBIAN_FRONTEND=noninteractive", "NO_COLOR=1")
}

func freeEnv(cwd string) []string {
	return append(childEnv(cwd), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
}

// lookFree finds a free command only in Termux's and Android's own bin
// folders, so a file Claude wrote can never be run as a "free" command.
func lookFree(name string) (string, error) {
	for _, d := range []string{filepath.Join(prefix(), "bin"), "/system/bin", "/usr/bin", "/bin"} {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s is not installed", name)
}

func bashPath() string {
	p := filepath.Join(prefix(), "bin", "bash")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	return "/bin/sh"
}

type RunResult struct {
	ExitCode  int
	Output    string
	Truncated bool
	TimedOut  bool
	Duration  time.Duration
}

// capWriter keeps the first and last part of a long output.
type capWriter struct {
	head, tail []byte
	limit      int
	total      int
}

func (w *capWriter) Write(p []byte) (int, error) {
	n0 := len(p)
	defer func() { w.total += n0 }()
	half := w.limit / 2
	if len(w.head) < half {
		n := min(half-len(w.head), len(p))
		w.head = append(w.head, p[:n]...)
		p = p[n:]
	}
	if len(p) > 0 {
		w.tail = append(w.tail, p...)
		if len(w.tail) > half {
			w.tail = append([]byte(nil), w.tail[len(w.tail)-half:]...)
		}
	}
	return n0, nil
}

func (w *capWriter) String() (string, bool) {
	if w.total <= len(w.head)+len(w.tail) {
		return string(w.head) + string(w.tail), false
	}
	return fmt.Sprintf("%s\n\n… [%d bytes left out] …\n\n%s", w.head, w.total-len(w.head)-len(w.tail), w.tail), true
}

const outputLimit = 1_000_000 // kept in memory; the reply is shortened by clipRun

func runProcess(ctx context.Context, cmd *exec.Cmd, timeout time.Duration) RunResult {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	w := &capWriter{limit: outputLimit}
	cmd.Stdout, cmd.Stderr = w, w
	if cmd.Stdin == nil {
		cmd.Stdin = bytes.NewReader(nil)
	}
	start := time.Now()
	res := RunResult{ExitCode: -1}
	if err := cmd.Start(); err != nil {
		res.Output = "could not start: " + err.Error()
		return res
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t := time.NewTimer(timeout)
	defer t.Stop()
	var err error
	select {
	case err = <-done:
	case <-t.C:
		res.TimedOut = true
		syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case err = <-done:
		case <-time.After(3 * time.Second):
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			err = <-done
		}
	case <-ctx.Done():
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		err = <-done
	}
	res.Duration = time.Since(start)
	var ee *exec.ExitError
	switch {
	case err == nil:
		res.ExitCode = 0
	case errors.As(err, &ee):
		res.ExitCode = ee.ExitCode()
	}
	res.Output, res.Truncated = w.String()
	return res
}

func runFree(ctx context.Context, d Decision, timeout time.Duration) RunResult {
	p, err := lookFree(d.Argv[0])
	if err != nil {
		return RunResult{ExitCode: 127, Output: err.Error()}
	}
	cmd := exec.Command(p, d.Argv[1:]...)
	cmd.Args[0] = d.Argv[0]
	cmd.Dir = d.Cwd
	cmd.Env = freeEnv(d.Cwd)
	return runProcess(ctx, cmd, timeout)
}

func runShell(ctx context.Context, shell, cwd string, timeout time.Duration) RunResult {
	cmd := exec.Command(bashPath(), "-c", shell)
	cmd.Dir = cwd
	cmd.Env = childEnv(cwd)
	return runProcess(ctx, cmd, timeout)
}

// ---- background jobs ---------------------------------------------------------

type JobMeta struct {
	ID      string    `json:"id"`
	Command string    `json:"command"`
	Cwd     string    `json:"cwd"`
	Started time.Time `json:"started"`
	PID     int       `json:"pid"`
	Tier    Tier      `json:"tier"`
}

type JobManager struct {
	dir string
	mu  sync.Mutex
}

func NewJobManager(dir string) *JobManager {
	os.MkdirAll(dir, 0o700)
	return &JobManager{dir: dir}
}

var reJobID = regexp.MustCompile(`^j[0-9]{3,}$`)

func (m *JobManager) nextID() string {
	ents, _ := os.ReadDir(m.dir)
	max := 0
	for _, e := range ents {
		if n, err := strconv.Atoi(strings.TrimPrefix(e.Name(), "j")); err == nil && n > max {
			max = n
		}
	}
	return fmt.Sprintf("j%03d", max+1)
}

// Start runs a command detached (own process group), so it keeps running if
// the server restarts. Output goes to out.log, the exit code to exit.
func (m *JobManager) Start(d Decision) (*JobMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := m.nextID()
	jd := filepath.Join(m.dir, id)
	if err := os.MkdirAll(jd, 0o700); err != nil {
		return nil, err
	}
	var inner string
	if d.Tier == TierFree {
		p, err := lookFree(d.Argv[0])
		if err != nil {
			return nil, err
		}
		q := []string{shellQuote(p)}
		for _, a := range d.Argv[1:] {
			q = append(q, shellQuote(a))
		}
		inner = strings.Join(q, " ")
	} else {
		inner = d.Shell
	}
	wrapper := `"$PTJ_BASH" -c "$PTJ_CMD" </dev/null >>"$PTJ_DIR/out.log" 2>&1; echo $? >"$PTJ_DIR/exit.tmp"; mv "$PTJ_DIR/exit.tmp" "$PTJ_DIR/exit"`
	cmd := exec.Command(bashPath(), "-c", wrapper)
	cmd.Dir = d.Cwd
	env := childEnv(d.Cwd)
	if d.Tier == TierFree {
		env = freeEnv(d.Cwd)
	}
	cmd.Env = append(env, "PTJ_BASH="+bashPath(), "PTJ_CMD="+inner, "PTJ_DIR="+jd)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	meta := &JobMeta{ID: id, Command: d.Display, Cwd: d.Cwd, Started: time.Now(), PID: cmd.Process.Pid, Tier: d.Tier}
	b, _ := json.MarshalIndent(meta, "", "  ")
	os.WriteFile(filepath.Join(jd, "meta.json"), b, 0o600)
	go cmd.Wait() // reap; the job itself writes its exit code
	return meta, nil
}

type JobStatus struct {
	JobMeta
	Running  bool `json:"running"`
	ExitCode *int `json:"exit_code,omitempty"`
	Bytes    int64
}

func (m *JobManager) Status(id string) (*JobStatus, error) {
	if !reJobID.MatchString(id) {
		return nil, fmt.Errorf("unknown job %q", id)
	}
	jd := filepath.Join(m.dir, id)
	b, err := os.ReadFile(filepath.Join(jd, "meta.json"))
	if err != nil {
		return nil, fmt.Errorf("unknown job %q", id)
	}
	var st JobStatus
	if err := json.Unmarshal(b, &st.JobMeta); err != nil {
		return nil, err
	}
	if eb, err := os.ReadFile(filepath.Join(jd, "exit")); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(eb))); err == nil {
			st.ExitCode = &n
		} else {
			st.Running = true
		}
	} else {
		st.Running = syscall.Kill(st.PID, 0) == nil
		if !st.Running {
			n := -1
			st.ExitCode = &n // killed or lost (e.g. Termux was stopped)
		}
	}
	if fi, err := os.Stat(filepath.Join(jd, "out.log")); err == nil {
		st.Bytes = fi.Size()
	}
	return &st, nil
}

func (m *JobManager) Output(id string, offset int64, max int) (string, int64, error) {
	if _, err := m.Status(id); err != nil {
		return "", 0, err
	}
	f, err := os.Open(filepath.Join(m.dir, id, "out.log"))
	if err != nil {
		return "", 0, nil
	}
	defer f.Close()
	fi, _ := f.Stat()
	if offset < 0 {
		offset = fi.Size() + offset
		if offset < 0 {
			offset = 0
		}
	}
	if offset > fi.Size() {
		offset = fi.Size()
	}
	buf := make([]byte, max)
	n, _ := f.ReadAt(buf, offset)
	return string(buf[:n]), offset + int64(n), nil
}

func (m *JobManager) List() []*JobStatus {
	ents, _ := os.ReadDir(m.dir)
	var out []*JobStatus
	for _, e := range ents {
		if st, err := m.Status(e.Name()); err == nil {
			out = append(out, st)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out
}

func (m *JobManager) Kill(id string) error {
	st, err := m.Status(id)
	if err != nil {
		return err
	}
	if !st.Running {
		return errors.New("the job is not running")
	}
	syscall.Kill(-st.PID, syscall.SIGCONT)
	syscall.Kill(-st.PID, syscall.SIGTERM)
	go func() {
		time.Sleep(5 * time.Second)
		syscall.Kill(-st.PID, syscall.SIGKILL)
	}()
	return nil
}

// PauseAll stops every running job's process group (used while an approval waits).
func (m *JobManager) PauseAll() []int {
	var pids []int
	for _, st := range m.List() {
		if st.Running {
			if syscall.Kill(-st.PID, syscall.SIGSTOP) == nil {
				pids = append(pids, st.PID)
			}
		}
	}
	return pids
}

func (m *JobManager) ResumeAll(pids []int) {
	for _, p := range pids {
		syscall.Kill(-p, syscall.SIGCONT)
	}
}
