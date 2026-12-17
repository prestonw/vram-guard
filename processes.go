//go:build darwin

package main

import (
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Package-level process cache shared with main.go's pollLoop.
// Also tracks the last-known top VRAM consumer app for app-aware eviction.
var (
	currentProcs   []ProcessInfo
	currentProcsMu sync.Mutex
	topConsumerApp string // name of the highest-RSS app from the last poll
)

// GetTopConsumerApp returns the name of the app with the highest RSS —
// the best available proxy for the top VRAM consumer without root.
func GetTopConsumerApp() string {
	currentProcsMu.Lock()
	defer currentProcsMu.Unlock()
	return topConsumerApp
}

// setTopConsumerApp updates the tracked top consumer from the latest poll.
func setTopConsumerApp(procs []ProcessInfo) {
	currentProcsMu.Lock()
	defer currentProcsMu.Unlock()
	if len(procs) > 0 {
		topConsumerApp = procs[0].Name
	}
}

// ProcessInfo holds per-process resident memory, used as a VRAM consumption proxy.
type ProcessInfo struct {
	PID   int
	Name  string
	RSS   int64 // bytes
	VRAM  int64 // best-effort VRAM attribution in bytes (0 = unknown)
	App   bool  // true if this is a user-facing application bundle
}

// ForegroundTracker polls macOS for the currently frontmost application.
// Used by the per-app VRAM budget system to know when to hint eviction/load.
type ForegroundTracker struct {
	currentPID   int
	currentName  string
	lastCheck    time.Time
	checkInterval time.Duration
	mu            sync.Mutex
}

var foregroundTracker = &ForegroundTracker{
	checkInterval: 2 * time.Second,
}

// getForegroundApp returns the PID and name of the frontmost application.
// Uses AppleScript via osascript (no root required) as the primary source,
// since lsappinfo front only returns an ASN without a PID on this OS version.
func (ft *ForegroundTracker) getForegroundApp() (int, string) {
	now := time.Now()
	ft.mu.Lock()
	if now.Sub(ft.lastCheck) < ft.checkInterval && ft.currentPID > 0 {
		defer ft.mu.Unlock()
		return ft.currentPID, ft.currentName
	}
	ft.mu.Unlock()

	// Get frontmost app name via AppleScript
	out, err := exec.Command("osascript", "-e", `tell application "System Events" to get name of first process whose frontmost is true`).Output()
	if err != nil {
		return 0, ""
	}
	name := strings.TrimSpace(string(out))
	if name == "" {
		return 0, ""
	}

	// Try to resolve PID via lsappinfo info -app <name> pid
	pid := 0
	pidOut, err := exec.Command("lsappinfo", "info", "-app", name, "pid").Output()
	if err == nil {
		pidText := strings.TrimSpace(string(pidOut))
		// Format: "pid"=563 or pid="1234"
		if strings.Contains(pidText, `"pid"=`) {
			pidStr := strings.SplitN(pidText, `"pid"=`, 2)[1]
			pidStr = strings.Trim(pidStr, `" \n`)
			pid, _ = strconv.Atoi(pidStr)
		} else if strings.Contains(pidText, `pid="`) {
			pidStr := strings.SplitN(pidText, `pid="`, 2)[1]
			pidStr = strings.Trim(pidStr, `" \n`)
			pid, _ = strconv.Atoi(pidStr)
		}
	}

	ft.mu.Lock()
	ft.currentPID = pid
	ft.currentName = name
	ft.lastCheck = now
	ft.mu.Unlock()
	return pid, name
}

// getTopProcesses returns the top n user processes by RSS.
// RSS is the best available per-process VRAM proxy without root privileges —
// GPU-heavy apps (browsers, creative tools) consistently top both RSS and VRAM.
func getTopProcesses(n int) []ProcessInfo {
	out, err := exec.Command("ps", "-A", "-o", "pid=,rss=,comm=").Output()
	if err != nil {
		return nil
	}

	selfPID := os.Getpid()
	var procs []ProcessInfo
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid <= 1 || pid == selfPID {
			continue
		}
		rss, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || rss < 10240 { // skip < 10 MB
			continue
		}
		name := fields[2]
		if strings.HasPrefix(name, "(") {
			continue // kernel thread placeholder
		}
		if idx := strings.LastIndex(name, "/"); idx >= 0 {
			name = name[idx+1:]
		}
		// Heuristic: user-facing apps have .app bundle names
		app := strings.HasSuffix(name, ".app") || strings.HasSuffix(name, "Helper")
		procs = append(procs, ProcessInfo{PID: pid, Name: name, RSS: rss * 1024, App: app})
	}

	sort.Slice(procs, func(i, j int) bool { return procs[i].RSS > procs[j].RSS })
	if len(procs) > n {
		procs = procs[:n]
	}
	return procs
}

// killProcAtIndex confirms with the user then kills the process at slot i.
func killProcAtIndex(i int) {
	currentProcsMu.Lock()
	if i >= len(currentProcs) {
		currentProcsMu.Unlock()
		return
	}
	p := currentProcs[i]
	currentProcsMu.Unlock()
	confirmAndKill(p.PID, p.Name)
}

// autoKillTopConsumer kills the process with the highest RSS without confirmation.
// Used by opt-in auto-kill when VRAM is critical.
func autoKillTopConsumer() {
	currentProcsMu.Lock()
	if len(currentProcs) == 0 {
		currentProcsMu.Unlock()
		return
	}
	p := currentProcs[0]
	currentProcsMu.Unlock()
	dbgf("autoKill: killing %s (PID %d, RSS %s)", p.Name, p.PID, fmtMB(p.RSS))
	exec.Command("kill", strconv.Itoa(p.PID)).Run() //nolint:errcheck
	go osNotify("VRAM Guard", "Auto-killed "+p.Name+" to free VRAM")
}

func truncateName(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max-3] + "..."
}
