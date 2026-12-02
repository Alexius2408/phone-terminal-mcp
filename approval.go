package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Approver asks the user on the phone with a Termux:API notification.
// Only one request can wait at a time; while it waits nothing else runs and
// background jobs are paused, so no process started by Claude can press the
// Allow button.
type Approver struct {
	mu       sync.Mutex // held while a request is waiting
	execLock *sync.RWMutex
	jobs     *JobManager
	dir      string
	self     string
	recent   []time.Time
	recentMu sync.Mutex
	notify   func(args []string) error // replaced in tests
}

type ApprovalRequest struct {
	Kind    string // "TERMUX", "ADB", "FILES"
	Tier    Tier
	Title   string
	Body    string
	Timeout time.Duration
}

var errBusy = errors.New("another approval is already waiting on the phone; wait for it and try again")

func NewApprover(dir string, execLock *sync.RWMutex, jobs *JobManager) *Approver {
	self, err := os.Executable()
	if err != nil {
		self = filepath.Join(home(), "bin", "phone-terminal")
	}
	os.MkdirAll(dir, 0o700)
	return &Approver{dir: dir, self: self, execLock: execLock, jobs: jobs, notify: runTermuxNotification}
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func runTermuxNotification(args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "termux-notification", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("termux-notification: %v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func removeNotification(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	exec.CommandContext(ctx, "termux-notification-remove", id).Run()
}

func (a *Approver) rateLimited(max int) bool {
	a.recentMu.Lock()
	defer a.recentMu.Unlock()
	now := time.Now()
	keep := a.recent[:0]
	for _, t := range a.recent {
		if now.Sub(t) < time.Minute {
			keep = append(keep, t)
		}
	}
	a.recent = keep
	if len(a.recent) >= max {
		return true
	}
	a.recent = append(a.recent, now)
	return false
}

// Ask blocks until the user taps Allow or Cancel, the timeout passes, or ctx
// ends. It returns true only for Allow. The caller must hold no exec lock.
func (a *Approver) Ask(ctx context.Context, req ApprovalRequest, maxPerMinute int) (bool, string, error) {
	if !a.mu.TryLock() {
		return false, "busy", errBusy
	}
	defer a.mu.Unlock()
	if a.rateLimited(maxPerMinute) {
		return false, "rate-limited", fmt.Errorf("more than %d approval requests in one minute — refused automatically so you don't get flooded", maxPerMinute)
	}
	// Stop everything Claude started while the question is open.
	a.execLock.Lock()
	defer a.execLock.Unlock()
	if a.jobs != nil {
		paused := a.jobs.PauseAll()
		defer a.jobs.ResumeAll(paused)
	}

	id := randHex(6)
	nonce := randHex(16)
	pending := filepath.Join(a.dir, id+".pending")
	decision := filepath.Join(a.dir, id+".decision")
	if err := os.WriteFile(pending, []byte(nonce+"\n"), 0o600); err != nil {
		return false, "error", err
	}
	defer os.Remove(pending)
	defer os.Remove(decision)

	nid := "pt-" + id
	short := nonce[:6]
	title := fmt.Sprintf("Phone Terminal [%s]: %s", req.Kind, req.Title)
	body := req.Body
	if len(body) > 3500 {
		body = body[:3500] + "\n… (cut, " + fmt.Sprint(len(req.Body)) + " characters in total — tap Cancel if you can't see all of it)"
	}
	body += fmt.Sprintf("\n\nRequest %s · %s", short, map[Tier]string{TierAsk: "ask first", TierAlways: "always ask"}[req.Tier])
	approve := func(choice string) string {
		return fmt.Sprintf("HOME=%s %s approve %s %s %s", shellQuote(home()), shellQuote(a.self), id, nonce, choice)
	}
	args := []string{
		"--id", nid, "--title", title, "--content", body,
		"--priority", "max", "--ongoing", "--group", "pt-ask",
		"--vibrate", "300,150,300,150,300", "--sound",
		"--button1", "Allow", "--button1-action", approve("allow"),
		"--button2", "Cancel", "--button2-action", approve("deny"),
	}
	if err := a.notify(args); err != nil {
		return false, "error", fmt.Errorf("could not show the approval notification: %v", err)
	}
	defer removeNotification(nid)

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return false, "cancelled", errors.New("the request was cancelled before you answered")
		case <-deadline.C:
			return false, "timeout", fmt.Errorf("no answer on the phone within %d seconds — cancelled", int(timeout.Seconds()))
		case <-tick.C:
			b, err := os.ReadFile(decision)
			if err != nil {
				continue
			}
			f := strings.Fields(string(b))
			if len(f) != 2 || subtle.ConstantTimeCompare([]byte(f[0]), []byte(nonce)) != 1 {
				os.Remove(decision)
				continue
			}
			if f[1] == "allow" {
				return true, "allowed", nil
			}
			return false, "denied", errors.New("you tapped Cancel on the phone")
		}
	}
}

var reID = regexp.MustCompile(`^[0-9a-f]{12}$`)
var reNonce = regexp.MustCompile(`^[0-9a-f]{32}$`)

// approveCLI is what the notification buttons run.
func approveCLI(dir, id, nonce, choice string) error {
	if !reID.MatchString(id) || !reNonce.MatchString(nonce) || (choice != "allow" && choice != "deny") {
		return errors.New("usage: phone-terminal approve <id> <nonce> allow|deny")
	}
	b, err := os.ReadFile(filepath.Join(dir, id+".pending"))
	if err != nil {
		return errors.New("no such request is waiting (already answered or timed out)")
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(string(b))), []byte(nonce)) != 1 {
		return errors.New("wrong request code")
	}
	tmp := filepath.Join(dir, id+".decision.tmp")
	if err := os.WriteFile(tmp, []byte(nonce+" "+choice+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, id+".decision"))
}

func shellQuote(s string) string {
	if s != "" && regexp.MustCompile(`^[A-Za-z0-9_./:=+-]+$`).MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
