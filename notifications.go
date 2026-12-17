//go:build darwin

package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// notificationsMuted is a global kill-switch for all VRAM Guard notifications.
// When true, osNotify() is a no-op. Persisted across restarts.
var notificationsMuted atomic.Bool

// notificationsPrefPath returns the path to the persisted mute preference.
func notificationsPrefPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "VRAMGuard", "notifications")
}

// loadNotificationsMuted reads the persisted mute preference.
func loadNotificationsMuted() bool {
	data, err := os.ReadFile(notificationsPrefPath())
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(data)) == "1"
}

// saveNotificationsMuted persists the current mute preference.
func saveNotificationsMuted(muted bool) {
	dir := filepath.Dir(notificationsPrefPath())
	_ = os.MkdirAll(dir, 0755)
	if muted {
		_ = os.WriteFile(notificationsPrefPath(), []byte("1"), 0644)
	} else {
		_ = os.WriteFile(notificationsPrefPath(), []byte("0"), 0644)
	}
}

// notificationsMutedLabel returns the menu title reflecting current mute state.
func notificationsMutedLabel() string {
	if notificationsMuted.Load() {
		return "Mute Notifications: On  🔇"
	}
	return "Mute Notifications: Off"
}

// toggleNotifications flips the global mute flag and persists it.
func toggleNotifications() {
	newState := !notificationsMuted.Load()
	notificationsMuted.Store(newState)
	saveNotificationsMuted(newState)
	dbgf("notifications: muted=%v", newState)
}

// mutedOsNotify sends a notification only if notifications are not muted.
func mutedOsNotify(title, message string) {
	if notificationsMuted.Load() {
		return
	}
	osNotify(title, message)
}
