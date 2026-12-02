package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var rePackage = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z0-9_]+)+$`)

// rishRun runs one command with ADB (shell user) rights through Shizuku.
func rishRun(ctx context.Context, c *Config, command string, timeout time.Duration) RunResult {
	if _, err := os.Stat(c.Rish); err != nil {
		return RunResult{ExitCode: 127, Output: "rish not found at " + c.Rish}
	}
	cmd := exec.Command(c.Rish, "-c", command)
	cmd.Dir = home()
	cmd.Env = androidEnv(append(childEnv(home()), "RISH_APPLICATION_ID=com.termux", "HOME="+home()))
	return runProcess(ctx, cmd, timeout)
}

// Android's own variables that app_process (used by rish) needs. Programs
// started by the settings app may get a reduced environment without them.
var androidVars = []string{"ANDROID_DATA", "ANDROID_ROOT", "ANDROID_ART_ROOT", "ANDROID_I18N_ROOT", "ANDROID_TZDATA_ROOT",
	"ANDROID_RUNTIME_ROOT", "ANDROID_ASSETS", "ANDROID_STORAGE", "EXTERNAL_STORAGE", "BOOTCLASSPATH",
	"DEX2OATBOOTCLASSPATH", "SYSTEMSERVERCLASSPATH", "STANDALONE_SYSTEMSERVER_JARS", "PREFIX", "LD_PRELOAD"}

// androidEnv fills missing Android variables from another process of the
// same app (Termux) that has them, e.g. the running phone-terminal server.
func androidEnv(env []string) []string {
	have := map[string]bool{}
	for _, kv := range env {
		if i := strings.IndexByte(kv, '='); i > 0 {
			have[kv[:i]] = true
		}
	}
	if have["BOOTCLASSPATH"] && have["ANDROID_DATA"] && have["ANDROID_ROOT"] {
		return env
	}
	donor := findDonorEnv()
	for _, k := range androidVars {
		if have[k] {
			continue
		}
		if v, ok := donor[k]; ok {
			env = append(env, k+"="+v)
			have[k] = true
		}
	}
	for k, v := range map[string]string{"ANDROID_DATA": "/data", "ANDROID_ROOT": "/system",
		"ANDROID_ART_ROOT": "/apex/com.android.art", "ANDROID_I18N_ROOT": "/apex/com.android.i18n",
		"ANDROID_TZDATA_ROOT": "/apex/com.android.tzdata", "PREFIX": prefix()} {
		if !have[k] {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func findDonorEnv() map[string]string {
	ents, _ := os.ReadDir("/proc")
	uid := os.Getuid()
	for _, e := range ents {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		st, err := os.Stat(filepath.Join("/proc", e.Name()))
		if err != nil {
			continue
		}
		if sys, ok := st.Sys().(*syscall.Stat_t); !ok || int(sys.Uid) != uid {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "environ"))
		if err != nil || !bytes.Contains(b, []byte("BOOTCLASSPATH=")) {
			continue
		}
		m := map[string]string{}
		for _, kv := range bytes.Split(b, []byte{0}) {
			if i := bytes.IndexByte(kv, '='); i > 0 {
				m[string(kv[:i])] = string(kv[i+1:])
			}
		}
		return m
	}
	return map[string]string{}
}

func shizukuStatus(ctx context.Context, c *Config) (bool, string) {
	r := rishRun(ctx, c, "id -u", 15*time.Second)
	out := strings.TrimSpace(r.Output)
	if r.ExitCode == 0 && strings.HasSuffix(out, "2000") {
		return true, "Shizuku is running (shell user 2000)"
	}
	if r.ExitCode == 0 && strings.HasSuffix(out, "0") && out != "" {
		return true, "Shizuku is running with root"
	}
	missing := []string{}
	for _, k := range []string{"HOME", "BOOTCLASSPATH", "ANDROID_DATA"} {
		if os.Getenv(k) == "" {
			missing = append(missing, k)
		}
	}
	extra := ""
	if len(missing) > 0 {
		extra = " (started without " + strings.Join(missing, ", ") + ")"
	}
	return false, fmt.Sprintf("Shizuku is not reachable (exit %d): %s%s — open Shizuku and start it (Wireless debugging) after a reboot", r.ExitCode, lastLines(out, 3), extra)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	if s == "" {
		return "(no output)"
	}
	return s
}

func getprop(name string) string {
	out, err := exec.Command("getprop", name).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func deviceSdk() int {
	n, _ := strconv.Atoi(getprop("ro.build.version.sdk"))
	return n
}

func deviceAbis() []string {
	if l := getprop("ro.product.cpu.abilist"); l != "" {
		return strings.Split(l, ",")
	}
	return []string{"arm64-v8a"}
}

type AppEntry struct {
	Package     string `json:"package"`
	VersionCode string `json:"version_code,omitempty"`
}

func listApps(ctx context.Context, c *Config, system bool) ([]AppEntry, error) {
	flag := "-3"
	if system {
		flag = "-s"
	}
	r := rishRun(ctx, c, "pm list packages "+flag+" --show-versioncode", 30*time.Second)
	if r.ExitCode != 0 {
		return nil, errors.New(firstLine(r.Output))
	}
	var out []AppEntry
	for _, l := range strings.Split(r.Output, "\n") {
		l = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "package:"))
		if l == "" {
			continue
		}
		e := AppEntry{Package: l}
		if i := strings.Index(l, " versionCode:"); i >= 0 {
			e.Package, e.VersionCode = l[:i], strings.TrimSpace(l[i+len(" versionCode:"):])
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Package < out[j].Package })
	return out, nil
}

func isUserApp(ctx context.Context, c *Config, pkg string) (bool, error) {
	apps, err := listApps(ctx, c, false)
	if err != nil {
		return false, err
	}
	for _, a := range apps {
		if a.Package == pkg {
			return true, nil
		}
	}
	return false, nil
}

func appInfo(ctx context.Context, c *Config, pkg string) (string, error) {
	r := rishRun(ctx, c, "dumpsys package "+pkg, 30*time.Second)
	if r.ExitCode != 0 {
		return "", errors.New(firstLine(r.Output))
	}
	want := []string{"versionName=", "versionCode=", "installerPackageName=", "firstInstallTime=", "lastUpdateTime=",
		"targetSdk=", "minSdk=", "codePath=", "enabled=", "dataDir="}
	seen := map[string]bool{}
	var lines []string
	for _, l := range strings.Split(r.Output, "\n") {
		t := strings.TrimSpace(l)
		for _, w := range want {
			if strings.Contains(t, w) && !seen[t] {
				seen[t] = true
				lines = append(lines, t)
			}
		}
	}
	if len(lines) == 0 {
		return "", fmt.Errorf("%s is not installed", pkg)
	}
	return pkg + "\n" + strings.Join(lines, "\n"), nil
}

// ---- downloads from the web ------------------------------------------------------

func sha256File(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}
