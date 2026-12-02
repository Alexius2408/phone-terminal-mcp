// phone-terminal-mcp: an MCP server that lets Claude run Termux commands on
// the user's phone. Commands on the allow list run at once inside ~/claude,
// everything else waits for Allow on the phone.
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

var version = "dev" // set by the release build

func usage() {
	fmt.Fprint(os.Stderr, `phone-terminal `+version+`
usage:
  phone-terminal serve                     run the MCP server
  phone-terminal new-token                 print a new random token
  phone-terminal approve <id> <nonce> allow|deny   (used by the notification buttons)
  phone-terminal check shizuku|approvals|jobs|policy|notify
  phone-terminal classify '<command>'      show how a command would be treated
  phone-terminal version
`)
	os.Exit(2)
}

func main() {
	log.SetFlags(0)
	setLocalZone()
	if len(os.Args) < 2 {
		usage()
	}
	cfgStore := NewConfigStore(envFilePath())
	switch os.Args[1] {
	case "serve":
		serve(cfgStore)
	case "new-token":
		fmt.Println(randHex(32))
	case "approve":
		if len(os.Args) != 5 {
			usage()
		}
		if err := approveCLI(filepath.Join(stateDir(), "approvals"), os.Args[2], os.Args[3], os.Args[4]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "check":
		if len(os.Args) != 3 {
			usage()
		}
		os.Exit(check(cfgStore, os.Args[2]))
	case "classify":
		if len(os.Args) != 3 {
			usage()
		}
		cfg := cfgStore.Get()
		cwd := cfg.Workspace
		if b, err := os.ReadFile(filepath.Join(stateDir(), "cwd")); err == nil && strings.TrimSpace(string(b)) != "" {
			cwd = strings.TrimSpace(string(b))
		}
		d := classifyCommand(os.Args[2], cwd, cfg)
		fmt.Printf("%s\nfolder: %s\n", d.String(), d.Cwd)
	case "version", "--version", "-v":
		fmt.Println("phone-terminal " + version)
	default:
		usage()
	}
}

func serve(store *ConfigStore) {
	cfg := store.Get()
	if err := cfg.validate(); err != nil {
		log.Fatalf("config: %v", err)
	}
	s := NewServer(store, stateDir())
	srv := &http.Server{Addr: cfg.Addr, Handler: s, ReadHeaderTimeout: 15 * time.Second, WriteTimeout: 260 * time.Second, IdleTimeout: 120 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go func() {
		<-ctx.Done()
		log.Printf("shutting down")
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(c)
	}()
	log.Printf("phone-terminal %s serving MCP on http://%s/mcp (workspace %s)", version, cfg.Addr, cfg.Workspace)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("listen: %v", err)
	}
}

func check(store *ConfigStore, what string) int {
	cfg := store.Get()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	state := stateDir()
	switch what {
	case "shizuku":
		ok, msg := shizukuStatus(ctx, cfg)
		fmt.Println(msg)
		if !ok {
			return 1
		}
		if _, err := os.Stat(filepath.Join(home(), "storage", "shared", "Download")); err != nil {
			fmt.Println("shared storage not set up — run termux-setup-storage")
			return 1
		}
		fmt.Println("shared storage ok")
	case "approvals":
		entries := readAuditTail(filepath.Join(state, "audit.log"), 400)
		n := 0
		for i := len(entries) - 1; i >= 0 && n < 25; i-- {
			e := entries[i]
			if e.Decision == "free" {
				continue
			}
			n++
			what := e.What
			if len(what) > 160 {
				what = what[:160] + "…"
			}
			fmt.Printf("%s  %-14s %-10s %s\n", e.Time, e.Tool, e.Decision, strings.ReplaceAll(what, "\n", " ⏎ "))
		}
		if n == 0 {
			fmt.Println("no approvals yet")
		}
	case "jobs":
		list := NewJobManager(filepath.Join(state, "jobs")).List()
		if len(list) == 0 {
			fmt.Println("no jobs")
		}
		for i, j := range list {
			if i >= 20 {
				break
			}
			st := "running"
			if !j.Running && j.ExitCode != nil {
				st = fmt.Sprintf("exit %d", *j.ExitCode)
			}
			fmt.Printf("%s  %-8s %s  %s\n", j.ID, st, j.Started.Format("02 Jan 15:04"), j.Command)
		}
	case "policy":
		fmt.Printf("free commands: %s\nClaude's folder: %s\nblocked:\n  %s\nShizuku commands: %s\n",
			strings.Join(cfg.FreeCommandList, " "), strings.Join(cfg.FreeRoots, ", "), strings.Join(cfg.Blocked, "\n  "),
			cfg.RishRun)
	case "notify":
		ap := NewApprover(filepath.Join(state, "approvals"), &sync.RWMutex{}, nil)
		fmt.Println("A test notification is on the phone now — tap Allow or Cancel (60 s).")
		ok, decision, err := ap.Ask(ctx, ApprovalRequest{Kind: "TEST", Tier: TierAsk, Title: "Test", Body: "This is only a test. Tap Allow or Cancel.", Timeout: 60 * time.Second}, 30)
		fmt.Printf("result: %s\n", decision)
		if err != nil && decision != "denied" {
			fmt.Println(err)
			return 1
		}
		_ = ok
	default:
		usage()
	}
	return 0
}
