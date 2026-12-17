//go:build darwin

package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os/exec"
	"regexp"
	"strconv"
)

// VRAMStats holds current GPU memory state.
type VRAMStats struct {
	UsedBytes     int64
	TotalBytes    int64
	Percent       int
	SysMemBytes   int64 // inUseSysMemoryBytes — system RAM currently used as GPU overflow
	OrphanedBytes int64 // orphanedReusableVidMemoryBytes — VRAM held idle by driver, reclaimable
}

// PerAppVRAM holds per-application VRAM attribution data.
// Per-process VRAM counters require root access via IOKit, so we use RSS as the
// primary proxy and supplement with ioreg where available.
type PerAppVRAM struct {
	PID       int
	Name      string
	VRAMBytes int64 // best-effort VRAM attribution
	RSSBytes  int64
	Foreground bool
}

// Real key names confirmed via `ioreg -r -w 0 -c IOAccelerator | grep -i vram` on target machine.
//
// AMD Radeon discrete GPU (2011 iMac):
//   "inUseVidMemoryBytes" = used discrete VRAM
//   "vramFreeBytes"       = free discrete VRAM (first occurrence = AMD entry, before Intel entry)
//
// Intel HD 3000 integrated GPU (second entry in output):
//   "vramUsedBytes" = used shared VRAM (tiny; irrelevant for our purposes)
var (
	// inUseVidMemoryBytes only appears in the AMD discrete GPU block.
	reUsed = regexp.MustCompile(`"inUseVidMemoryBytes"\s*=\s*(\d+)`)
	// vramFreeBytes appears in both AMD and Intel blocks; first match is AMD.
	reFree     = regexp.MustCompile(`"vramFreeBytes"\s*=\s*(\d+)`)
	reSysMem   = regexp.MustCompile(`"inUseSysMemoryBytes"\s*=\s*(\d+)`)
	reOrphaned = regexp.MustCompile(`"orphanedReusableVidMemoryBytes"\s*=\s*(\d+)`)
)

// getVRAMStats queries ioreg for live VRAM usage on the AMD discrete GPU.
// Total is derived from used+free (the driver-managed pool, ~438 MB on 512 MB hardware).
// This is more accurate than the declared 512 MB because ~74 MB is firmware-reserved.
// logVRAMCounter gates debug logging so ioreg output is only written on first call
// and then again every ~60 polls (~5 min) to avoid flooding the log.
var logVRAMCounter int

func getVRAMStats() (VRAMStats, error) {
	out, err := exec.Command("ioreg", "-r", "-w", "0", "-c", "IOAccelerator").Output()
	if err != nil {
		dbgf("getVRAMStats: ioreg failed: %v", err)
		return VRAMStats{}, fmt.Errorf("ioreg: %w", err)
	}

	// Log full ioreg output on first call and every 60 polls (~5 min).
	logVRAMCounter++
	if logVRAMCounter == 1 || logVRAMCounter%60 == 0 {
		dbgSection(fmt.Sprintf("ioreg IOAccelerator (poll #%d)", logVRAMCounter))
		dbgWrite(string(out) + "\n")
	}

	text := string(out)
	usedMatch := reUsed.FindStringSubmatch(text)
	freeMatch := reFree.FindStringSubmatch(text)

	if len(usedMatch) < 2 {
		dbgf("getVRAMStats: inUseVidMemoryBytes not found in ioreg output")
		return VRAMStats{}, fmt.Errorf("inUseVidMemoryBytes not found — GPU driver may not expose it via IOAccelerator")
	}
	if len(freeMatch) < 2 {
		dbgf("getVRAMStats: vramFreeBytes not found in ioreg output")
		return VRAMStats{}, fmt.Errorf("vramFreeBytes not found in IOAccelerator output")
	}

	used, _ := strconv.ParseInt(usedMatch[1], 10, 64)
	free, _ := strconv.ParseInt(freeMatch[1], 10, 64)
	total := used + free

	if total == 0 {
		dbgf("getVRAMStats: total is zero (used=%d free=%d)", used, free)
		return VRAMStats{}, fmt.Errorf("total VRAM is zero — unexpected ioreg values")
	}

	pct := int(float64(used) / float64(total) * 100)
	if pct > 100 {
		pct = 100
	}

	var sysMem, orphaned int64
	if m := reSysMem.FindStringSubmatch(text); len(m) == 2 {
		sysMem, _ = strconv.ParseInt(m[1], 10, 64)
	}
	if m := reOrphaned.FindStringSubmatch(text); len(m) == 2 {
		orphaned, _ = strconv.ParseInt(m[1], 10, 64)
	}

	// Log every reading at trace level (concise)
	dbgf("VRAM  used=%d free=%d total=%d pct=%d%% sysMem=%d orphaned=%d", used, free, total, pct, sysMem, orphaned)

	return VRAMStats{UsedBytes: used, TotalBytes: total, Percent: pct, SysMemBytes: sysMem, OrphanedBytes: orphaned}, nil
}

// getPerAppVRAM returns best-effort per-application VRAM attribution.
// It combines ioreg totals with per-process RSS as a proxy.
// True per-process VRAM requires root access to IOKit IOAccelerator2 classes,
// which this tool intentionally does not require.
func getPerAppVRAM(procs []ProcessInfo, foregroundPID int) []PerAppVRAM {
	stats, err := getVRAMStats()
	totalVRAM := stats.UsedBytes
	if err != nil {
		totalVRAM = 0
	}

	var result []PerAppVRAM
	for _, p := range procs {
		pa := PerAppVRAM{
			PID:         p.PID,
			Name:        p.Name,
			RSSBytes:    p.RSS,
			Foreground:  p.PID == foregroundPID,
		}
		// Best-effort VRAM attribution: scale RSS against total VRAM used.
		// This is a heuristic — GPU-heavy apps dominate both RSS and VRAM.
		if totalVRAM > 0 && p.RSS > 0 {
			pa.VRAMBytes = p.RSS // RSS is the best available proxy without root
		}
		result = append(result, pa)
	}
	return result
}

// makeIcon returns a minimal 16x16 dark-gray PNG for the menu bar icon.
// macOS renders the SetTitle() text beside it, so the icon is intentionally minimal.
func makeIcon() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	fg := color.RGBA{60, 60, 60, 255}
	bg := color.RGBA{0, 0, 0, 0}

	// Simple GPU "chip" outline: border square with two vertical pin lines
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			onBorder := x == 1 || x == 14 || y == 1 || y == 14
			isPins := (x == 5 || x == 10) && y >= 4 && y <= 11
			if onBorder || isPins {
				img.Set(x, y, fg)
			} else {
				img.Set(x, y, bg)
			}
		}
	}

	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}
