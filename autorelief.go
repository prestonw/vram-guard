//go:build darwin

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// AutoReliefMode controls how aggressively VRAM pressure is automatically relieved.
//
// The mechanism: running /usr/bin/purge flushes the inactive file-system page cache,
// which tightens system memory pressure. The AMD GPU kext listens for VM pressure
// notifications and responds by evicting orphaned VRAM buffers (the ~150-240 MB of
// freed-but-retained texture cache) into GART-backed system RAM — effectively freeing
// physical VRAM headroom without any visible disruption.
//
// At higher modes a display sleep/wake kick is added for deeper reclamation when
// purge alone isn't enough.
type AutoReliefMode int32

const (
	AutoReliefOff        AutoReliefMode = iota // no automatic actions
	AutoReliefGentle                           // purge when VRAM > 70%
	AutoReliefModerate                         // purge > 65%; sleep kick > 80%
	AutoReliefAggressive                       // purge > 60%; sleep kick > 75%
)

var autoReliefModeVal atomic.Int32 // read by pollLoop, written by click handler

// Package-level state — only accessed from the single pollLoop goroutine, no mutex needed.
var (
	arConsecPurge int
	arConsecSleep int
	arLastPurge   time.Time
	arLastSleep   time.Time
	arLastNotify  time.Time // last VRAM pressure notification
	arKillEnabled bool      // opt-in: automatically kill top VRAM consumer at 95%
)

func autoReliefPrefPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "VRAMGuard", "autorelief")
}

// loadAutoReliefMode reads the persisted mode from disk.
// Returns AutoReliefOff if the file is missing or invalid.
func loadAutoReliefMode() AutoReliefMode {
	data, err := os.ReadFile(autoReliefPrefPath())
	if err != nil {
		return AutoReliefOff
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || n < int(AutoReliefOff) || n > int(AutoReliefAggressive) {
		return AutoReliefOff
	}
	return AutoReliefMode(n)
}

// saveAutoReliefMode persists the current mode to disk.
func saveAutoReliefMode(m AutoReliefMode) {
	dir := filepath.Dir(autoReliefPrefPath())
	_ = os.MkdirAll(dir, 0755)
	_ = os.WriteFile(autoReliefPrefPath(), []byte(strconv.Itoa(int(m))), 0644)
}

func currentAutoReliefMode() AutoReliefMode {
	return AutoReliefMode(autoReliefModeVal.Load())
}

// cycleAutoReliefMode advances to the next mode, persists it, and returns the new label.
func cycleAutoReliefMode() string {
	next := (AutoReliefMode(autoReliefModeVal.Load()) + 1) % 4
	autoReliefModeVal.Store(int32(next))
	saveAutoReliefMode(next)
	label := autoReliefLabel(next)
	dbgf("autoRelief mode → %s", label)
	return label
}

func autoReliefLabel(m AutoReliefMode) string {
	switch m {
	case AutoReliefGentle:
		return "Auto-Relief: Gentle  (purge >70%)"
	case AutoReliefModerate:
		return "Auto-Relief: Moderate  (purge >65%, sleep >80%)"
	case AutoReliefAggressive:
		return "Auto-Relief: Aggressive  (purge >60%, sleep >75%)"
	default:
		return "Auto-Relief: Off"
	}
}

// autoKillLabel returns the menu title reflecting the opt-in auto-kill state.
func autoKillLabel() string {
	if arKillEnabled {
		return "Auto-Kill Top Consumer: On  ⚠"
	}
	return "Auto-Kill Top Consumer: Off"
}

// autoKillPrefPath returns the path to the persisted auto-kill preference.
func autoKillPrefPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "VRAMGuard", "autokill")
}

// loadAutoKillEnabled reads the persisted auto-kill preference from disk.
// Returns false if the file is missing or invalid.
func loadAutoKillEnabled() bool {
	data, err := os.ReadFile(autoKillPrefPath())
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(data)) == "1"
}

// saveAutoKillEnabled persists the current auto-kill preference to disk.
func saveAutoKillEnabled(enabled bool) {
	dir := filepath.Dir(autoKillPrefPath())
	_ = os.MkdirAll(dir, 0755)
	if enabled {
		_ = os.WriteFile(autoKillPrefPath(), []byte("1"), 0644)
	} else {
		_ = os.WriteFile(autoKillPrefPath(), []byte("0"), 0644)
	}
}

// toggleAutoKill flips the opt-in auto-kill flag and persists it.
func toggleAutoKill() {
	arKillEnabled = !arKillEnabled
	saveAutoKillEnabled(arKillEnabled)
	dbgf("autoKill → %v", arKillEnabled)
}

// checkAutoRelief is called once per poll tick from pollLoop.
// It fires non-disruptive recovery actions automatically based on the configured mode.
func checkAutoRelief(pct int, topProc ProcessInfo) {
	mode := currentAutoReliefMode()
	if mode == AutoReliefOff {
		arConsecPurge = 0
		arConsecSleep = 0
		return
	}

	var purgeThresh, sleepThresh int
	switch mode {
	case AutoReliefGentle:
		purgeThresh = 70
		sleepThresh = 0 // no auto sleep in gentle mode
	case AutoReliefModerate:
		purgeThresh = 65
		sleepThresh = 80
	case AutoReliefAggressive:
		purgeThresh = 60
		sleepThresh = 75
	}

	// Count consecutive polls above each threshold
	if pct >= purgeThresh {
		arConsecPurge++
	} else {
		arConsecPurge = 0
	}
	if sleepThresh > 0 && pct >= sleepThresh {
		arConsecSleep++
	} else {
		arConsecSleep = 0
	}

	// VRAM pressure notifications — fire once per threshold crossing, max once per minute
	now := time.Now()
	if pct >= 90 && now.Sub(arLastNotify) > time.Minute {
		arLastNotify = now
		dbgf("autoRelief: VRAM pressure notification (VRAM %d%%)", pct)
		go osNotify("VRAM Guard", "VRAM critical: "+strconv.Itoa(pct)+"% used — consider quitting GPU-heavy apps")
	} else if pct >= 75 && pct < 90 && now.Sub(arLastNotify) > time.Minute {
		arLastNotify = now
		dbgf("autoRelief: VRAM pressure notification (VRAM %d%%)", pct)
		go osNotify("VRAM Guard", "VRAM high: "+strconv.Itoa(pct)+"% used — top consumer: "+topProc.Name)
	}

	// Opt-in auto-kill: if VRAM is critical (>=95%) and enabled, kill the top consumer
	if arKillEnabled && pct >= 95 && topProc.PID > 0 && topProc.PID != os.Getpid() {
		dbgf("autoRelief: auto-killing top consumer %s (PID %d, VRAM %d%%)", topProc.Name, topProc.PID, pct)
		go confirmAndKill(topProc.PID, topProc.Name+" (auto-kill)")
		return // don't also purge this cycle
	}

	// Purge: trigger after 2 consecutive polls (10 s), cooldown 90 s
	if arConsecPurge >= 2 && now.Sub(arLastPurge) > 90*time.Second {
		arLastPurge = now
		arConsecPurge = 0
		dbgf("autoRelief: purging inactive memory (VRAM %d%%)", pct)
		go purgeInactive()
	}

	// Display sleep kick: trigger after 3 consecutive polls (15 s), cooldown 3 min
	if sleepThresh > 0 && arConsecSleep >= 3 && now.Sub(arLastSleep) > 3*time.Minute {
		arLastSleep = now
		arConsecSleep = 0
		dbgf("autoRelief: display sleep kick (VRAM %d%%)", pct)
		go displaySleepKick()
	}
}
