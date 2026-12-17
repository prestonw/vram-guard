//go:build darwin

// VRAM Guard — macOS menu bar GPU memory monitor for OpenCore Legacy Patcher systems.
//
// Build:
//   go mod tidy
//   go build -o vram-guard .
//   ./vram-guard
//
// To run without a Dock icon (proper menu-bar-only app), wrap in an .app bundle:
//   mkdir -p VRAMGuard.app/Contents/MacOS
//   cp vram-guard VRAMGuard.app/Contents/MacOS/VRAMGuard
//   /usr/libexec/PlistBuddy -c "Add :LSUIElement bool true" VRAMGuard.app/Contents/Info.plist
//   open VRAMGuard.app
//
// Add to Login Items: System Settings → General → Login Items → add VRAMGuard.app

package main

import (
	"fmt"
	"time"

	"fyne.io/systray"
)

const maxProcSlots = 5

func main() {
	initDebugLog()
	systray.Run(onReady, nil)
}

func onReady() {
	systray.SetIcon(makeIcon())
	systray.SetTitle("VRAM")
	systray.SetTooltip("VRAM Guard — GPU memory monitor")

	// Status line (disabled — display only)
	mStats := systray.AddMenuItem("Querying VRAM...", "Live GPU memory usage")
	mStats.Disable()
	systray.AddSeparator()

	// Top consumers section — shows per-app VRAM + RSS, foreground app highlighted
	mProcHeader := systray.AddMenuItem("Top GPU Consumers", "Click a process to kill it and free GPU memory")
	mProcHeader.Disable()
	procItems := make([]*systray.MenuItem, maxProcSlots)
	for i := range procItems {
		procItems[i] = systray.AddMenuItem("", "")
		procItems[i].Hide()
	}
	systray.AddSeparator()

	// Foreground indicator
	mForeground := systray.AddMenuItem("Foreground: —", "Currently active application")
	systray.AddSeparator()

	// Recovery actions — ordered least to most disruptive
	mSleep := systray.AddMenuItem("Display Sleep/Wake Kick", "pmset displaysleepnow — may unstick a hung compositor")
	mReload := systray.AddMenuItem("Gentle WindowServer Reload", "SIGHUP — compositor restarts without logging you out")
	mRestart := systray.AddMenuItem("Restart WindowServer  ⚠", "SIGKILL — frees all VRAM; you will be logged out")
	systray.AddSeparator()

	// Auto-relief — restore persisted mode, click to cycle through modes
	restoredMode := loadAutoReliefMode()
	autoReliefModeVal.Store(int32(restoredMode))

	// Restore persisted auto-kill state
	arKillEnabled = loadAutoKillEnabled()
	mAutoRelief := systray.AddMenuItem(autoReliefLabel(restoredMode), "Click to cycle: Off → Gentle → Moderate → Aggressive")

	// Auto-kill — opt-in, kills top VRAM consumer at 95%
	mAutoKill := systray.AddMenuItem(autoKillLabel(), "Opt-in: auto-kill top consumer when VRAM >= 95%")

	// Notifications — global mute toggle
	notificationsMuted.Store(loadNotificationsMuted())
	mNotifications := systray.AddMenuItem(notificationsMutedLabel(), "Toggle all VRAM Guard notifications on/off")
	systray.AddSeparator()

	// RAM disk — cache volatile data in system RAM to speed up SSD access
	mRamDisk := systray.AddMenuItem(ramDiskStateLabel(), "Create or remove a 2 GB RAM disk for volatile caches")
	systray.AddSeparator()

	mInfo := systray.AddMenuItem("GPU Details...", "Show VRAM breakdown in a dialog")
	systray.AddSeparator()
	mDebugOn := systray.AddMenuItem("Turn on Debugging", "Enable verbose logging to ~/Library/Logs/VRAMGuard/")
	mDebugLog := systray.AddMenuItem("Show Debug Log", "Open ~/Library/Logs/VRAMGuard/vramguard.log in Console.app")
	mDebugOff := systray.AddMenuItem("Turn off Debugging", "Disable verbose logging")
	mDebugLog.Hide()
	mDebugOff.Hide()
	systray.AddSeparator()

	mAbout := systray.AddMenuItem("About VRAM Guard…", "Version "+appVersion+" · "+githubURL)
	systray.AddSeparator()

	mLoginItem := systray.AddMenuItem(launchAtLoginLabel(), "Toggle launch at login via LaunchAgent")
	systray.AddSeparator()

	mUninstall := systray.AddMenuItem("Uninstall VRAM Guard…", "Remove app and login item")
	systray.AddSeparator()

	mQuit := systray.AddMenuItem("Quit VRAM Guard", "")

	// Start foreground tracking goroutine
	go foregroundTrackLoop(mForeground)

	// Detect existing RAM disk state on launch
	if ramDiskMounted() {
		ramDiskState = RamDiskOn
		mRamDisk.SetTitle(ramDiskStateLabel())
	}

	// Start main poll loop
	go pollLoop(mStats, procItems, mForeground, mAutoKill, mRamDisk, mNotifications)

	// Start click handler
	go handleClicks(procItems, mSleep, mReload, mRestart, mAutoRelief, mAutoKill, mRamDisk, mNotifications, mInfo, mDebugOn, mDebugLog, mDebugOff, mAbout, mLoginItem, mUninstall, mQuit)
}

// foregroundTrackLoop polls the frontmost app every 2 seconds and updates the menu.
// When the top VRAM consumer app goes background, it proactively pushes its VRAM
// to system RAM via purge — evicting orphaned buffers from the backgrounded app.
func foregroundTrackLoop(mForeground *systray.MenuItem) {
	lastPID := 0
	lastName := ""
	for {
		pid, name := foregroundTracker.getForegroundApp()
		if pid != lastPID && lastPID > 0 {
			// App switch detected — the previous app (lastName) went background
			// If the previous app was the top VRAM consumer, push its VRAM to system RAM
			topConsumer := GetTopConsumerApp()
			if lastName == topConsumer || lastName == "" {
				stats, err := getVRAMStats()
				if err == nil && stats.Percent >= 60 {
					dbgf("foregroundTrack: top consumer %s went background, VRAM %d%%, pushing to system RAM", lastName, stats.Percent)
					go osNotify("VRAM Guard", lastName+" moved to background — pushing VRAM to system RAM ("+fmt.Sprintf("%d%%", stats.Percent)+")")
					go purgeInactive()
				}
			}
		}
		if pid > 0 {
			mForeground.SetTitle(fmt.Sprintf("Foreground: %s", truncateName(name, 25)))
		}
		lastPID = pid
		lastName = name
		time.Sleep(2 * time.Second)
	}
}

func pollLoop(mStats *systray.MenuItem, procItems []*systray.MenuItem, mForeground *systray.MenuItem, mAutoKill *systray.MenuItem, mRamDisk *systray.MenuItem, mNotifications *systray.MenuItem) {
	update := func() {
		stats, err := getVRAMStats()
		if err != nil {
			systray.SetTitle("VRAM?")
			mStats.SetTitle("VRAM unavailable: " + err.Error())
		} else {
			label := fmt.Sprintf("%d%%", stats.Percent)
			switch {
			case stats.Percent >= 90:
				label = "!!" + label
			case stats.Percent >= 75:
				label = "!" + label
			}
			systray.SetTitle(label)

			mStats.SetTitle(fmt.Sprintf(
				"VRAM: %s / %s  (%d%%)",
				fmtMB(stats.UsedBytes),
				fmtMB(stats.TotalBytes),
				stats.Percent,
			))

			// Auto-relief with foreground context
			_, _ = foregroundTracker.getForegroundApp()
			procs := getTopProcesses(maxProcSlots)
			setTopConsumerApp(procs)

			topProc := ProcessInfo{PID: 0, Name: ""}
			if len(procs) > 0 {
				topProc = procs[0]
			}
			checkAutoRelief(stats.Percent, topProc)

			// Update RAM disk menu label to reflect current mount state
			mRamDisk.SetTitle(ramDiskStateLabel())
			// Update notifications mute label
			mNotifications.SetTitle(notificationsMutedLabel())
			// Update auto-kill menu label if state changed
			mAutoKill.SetTitle(autoKillLabel())

			// Update top process slots with per-app VRAM
			currentProcsMu.Lock()
			currentProcs = procs
			currentProcsMu.Unlock()
			for i, item := range procItems {
				if i < len(procs) {
					p := procs[i]
					item.SetTitle(fmt.Sprintf("%s  —  %s", truncateName(p.Name, 20), fmtMB(p.RSS)))
					item.SetTooltip(fmt.Sprintf("PID %d — RSS %s — click to force-quit", p.PID, fmtMB(p.RSS)))
					item.Show()
				} else {
					item.Hide()
				}
			}
		}
	}

	update() // immediate first read
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		update()
	}
}

func handleClicks(procItems []*systray.MenuItem, mSleep, mReload, mRestart, mAutoRelief, mAutoKill, mRamDisk, mNotifications, mInfo, mDebugOn, mDebugLog, mDebugOff, mAbout, mLoginItem, mUninstall, mQuit *systray.MenuItem) {
	for {
		select {
		case <-procItems[0].ClickedCh:
			go killProcAtIndex(0)
		case <-procItems[1].ClickedCh:
			go killProcAtIndex(1)
		case <-procItems[2].ClickedCh:
			go killProcAtIndex(2)
		case <-procItems[3].ClickedCh:
			go killProcAtIndex(3)
		case <-procItems[4].ClickedCh:
			go killProcAtIndex(4)
		case <-mSleep.ClickedCh:
			displaySleepKick()
		case <-mReload.ClickedCh:
			reloadWindowServer()
		case <-mRestart.ClickedCh:
			restartWindowServer()
		case <-mAutoRelief.ClickedCh:
			mAutoRelief.SetTitle(cycleAutoReliefMode())
		case <-mAutoKill.ClickedCh:
			toggleAutoKill()
			mAutoKill.SetTitle(autoKillLabel())
			state := "off"
			if arKillEnabled {
				state = "on"
			}
			go osNotify("VRAM Guard", "Auto-Kill Top Consumer: "+state)
		case <-mNotifications.ClickedCh:
			toggleNotifications()
			mNotifications.SetTitle(notificationsMutedLabel())
			state := "off"
			if notificationsMuted.Load() {
				state = "on"
			}
			// This notify is the last one before mute takes effect, or confirms unmute
			go mutedOsNotify("VRAM Guard", "Notifications: "+state)
		case <-mRamDisk.ClickedCh:
			if ramDiskMounted() {
				if err := removeRamDisk(); err != nil {
					osNotify("VRAM Guard", "RAM disk remove failed: "+err.Error())
				} else {
					osNotify("VRAM Guard", "RAM disk removed — caches restored to disk")
				}
			} else {
				if err := createRamDisk(); err != nil {
					osNotify("VRAM Guard", "RAM disk create failed: "+err.Error())
				} else {
					osNotify("VRAM Guard", "RAM disk created — caches moved to system RAM")
				}
			}
			mRamDisk.SetTitle(ramDiskStateLabel())
		case <-mInfo.ClickedCh:
			showGPUInfo()
		case <-mDebugOn.ClickedCh:
			enableDebug()
			mDebugOn.Hide()
			mDebugLog.Show()
			mDebugOff.Show()
		case <-mDebugLog.ClickedCh:
			openDebugLog()
		case <-mDebugOff.ClickedCh:
			disableDebug()
			mDebugLog.Hide()
			mDebugOff.Hide()
			mDebugOn.Show()
		case <-mAbout.ClickedCh:
			go showAbout()
		case <-mLoginItem.ClickedCh:
			go func() {
				if isLaunchAtLoginEnabled() {
					disableLaunchAtLogin()
				} else {
					if err := enableLaunchAtLogin(); err != nil {
						osNotify(appName, "Login item: "+err.Error())
					}
				}
				mLoginItem.SetTitle(launchAtLoginLabel())
			}()
		case <-mUninstall.ClickedCh:
			go uninstall()
		case <-mQuit.ClickedCh:
			systray.Quit()
			return
		}
	}
}

func fmtMB(b int64) string {
	return fmt.Sprintf("%d MB", b/(1024*1024))
}
