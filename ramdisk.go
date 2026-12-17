//go:build darwin

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// RamDiskState tracks whether the 2 GB RamCache disk is active.
type RamDiskState int

const (
	RamDiskOff RamDiskState = iota
	RamDiskOn
)

var ramDiskState RamDiskState = RamDiskOff

const (
	ramDiskName   = "RamCache"
	ramDiskMount  = "/Volumes/" + ramDiskName
	ramDiskSize   = 4194304 // 2 GB in 512-byte sectors
	ramCacheDir   = "VRAMGuard"
)

// cacheTargets are user-space volatile caches safe to move to RAM disk.
var cacheTargets = []struct {
	DiskPath  string
	RamPath   string
}{
	{filepath.Join(homeDir(), "Library", "Caches", "com.operasoftware.Opera"), filepath.Join(ramDiskMount, ramCacheDir, "Opera")},
	{filepath.Join(homeDir(), "Library", "Caches", "go-build"), filepath.Join(ramDiskMount, ramCacheDir, "go-build")},
	{filepath.Join(homeDir(), "Library", "Caches", "com.apple.remindd"), filepath.Join(ramDiskMount, ramCacheDir, "remindd")},
}

func homeDir() string {
	h, _ := os.UserHomeDir()
	return h
}

// ramDiskMounted checks if the RamCache volume is currently mounted.
func ramDiskMounted() bool {
	_, err := os.Stat(ramDiskMount)
	return err == nil
}

// ramDiskStateLabel returns a menu-friendly label for the current state.
func ramDiskStateLabel() string {
	if ramDiskMounted() {
		return "Remove RAM Disk (2 GB)"
	}
	return "Create RAM Disk (2 GB)"
}

// createRamDisk creates a 2 GB RAM disk, migrates volatile caches to it,
// and symlinks the original paths to the RAM disk locations.
func createRamDisk() error {
	if ramDiskMounted() {
		return fmt.Errorf("RAM disk already mounted at %s", ramDiskMount)
	}

	// Attach RAM disk
	out, err := exec.Command("hdiutil", "attach", "-nomount", fmt.Sprintf("ram://%d", ramDiskSize)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("hdiutil attach failed: %v\n%s", err, string(out))
	}
	// Parse device from output: /dev/diskN
	dev := ""
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "/dev/disk") {
			dev = strings.TrimSpace(line)
			break
		}
	}
	if dev == "" {
		return fmt.Errorf("could not parse device from hdiutil output: %s", string(out))
	}

	// Format as HFS+
	if out, err := exec.Command("diskutil", "eraseVolume", "HFS+", ramDiskName, dev).CombinedOutput(); err != nil {
		return fmt.Errorf("diskutil eraseVolume failed: %v\n%s", err, string(out))
	}

	// Create cache directory structure on RAM disk
	if err := os.MkdirAll(filepath.Join(ramDiskMount, ramCacheDir), 0755); err != nil {
		return fmt.Errorf("mkdir RAM cache dir: %v", err)
	}

	// Migrate each cache target
	for _, t := range cacheTargets {
		if err := migrateCacheToRAM(t.DiskPath, t.RamPath); err != nil {
			dbgf("ramdisk: failed to migrate %s: %v", t.DiskPath, err)
			continue
		}
		dbgf("ramdisk: migrated %s -> %s", t.DiskPath, t.RamPath)
	}

	ramDiskState = RamDiskOn
	dbgf("ramdisk: created at %s", ramDiskMount)
	return nil
}

// removeRamDisk removes symlinks, moves data back to disk, and ejects the RAM disk.
func removeRamDisk() error {
	if !ramDiskMounted() {
		return fmt.Errorf("RAM disk not mounted")
	}

	// Restore each cache target
	for _, t := range cacheTargets {
		if err := restoreCacheFromRAM(t.DiskPath, t.RamPath); err != nil {
			dbgf("ramdisk: failed to restore %s: %v", t.DiskPath, err)
			continue
		}
		dbgf("ramdisk: restored %s", t.DiskPath)
	}

	// Eject RAM disk
	if out, err := exec.Command("diskutil", "eject", ramDiskMount).CombinedOutput(); err != nil {
		return fmt.Errorf("diskutil eject failed: %v\n%s", err, string(out))
	}

	ramDiskState = RamDiskOff
	dbgf("ramdisk: removed")
	return nil
}

// migrateCacheToRAM moves a cache directory to the RAM disk and symlinks back.
func migrateCacheToRAM(diskPath, ramPath string) error {
	if _, err := os.Lstat(diskPath); err != nil {
		if os.IsNotExist(err) {
			return nil // nothing to migrate
		}
		return err
	}

	// If already a symlink, skip
	if isSymlink(diskPath) {
		return nil
	}

	// Move existing data to RAM disk
	if err := os.Rename(diskPath, ramPath); err != nil {
		return fmt.Errorf("move to RAM: %v", err)
	}

	// Create symlink back
	if err := os.Symlink(ramPath, diskPath); err != nil {
		// Try to move back on failure
		_ = os.Rename(ramPath, diskPath)
		return fmt.Errorf("create symlink: %v", err)
	}
	return nil
}

// restoreCacheFromRAM removes the symlink and moves data back from RAM disk.
func restoreCacheFromRAM(diskPath, ramPath string) error {
	if !isSymlink(diskPath) {
		return nil // not a symlink, nothing to restore
	}

	// Remove symlink
	if err := os.Remove(diskPath); err != nil {
		return err
	}

	// Move data back from RAM disk if it exists
	if _, err := os.Stat(ramPath); err == nil {
		if err := os.Rename(ramPath, diskPath); err != nil {
			return fmt.Errorf("move back from RAM: %v", err)
		}
	}
	return nil
}

// isSymlink checks if a path is a symbolic link.
func isSymlink(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeSymlink != 0
}

// ramDiskStatus returns a human-readable status string.
func ramDiskStatus() string {
	if ramDiskMounted() {
		out, _ := exec.Command("df", "-h", ramDiskMount).Output()
		lines := strings.Split(string(out), "\n")
		if len(lines) >= 2 {
			return strings.TrimSpace(lines[1])
		}
		return "mounted"
	}
	return "not mounted"
}
