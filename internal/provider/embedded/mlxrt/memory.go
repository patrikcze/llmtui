package mlxrt

import (
	"fmt"
	"math"
	"strings"
)

// macOS XNU VM memory pressure levels (DISPATCH_MEMORYPRESSURE_*).
const (
	vmPressureNormal   uint32 = 1
	vmPressureWarn     uint32 = 2
	vmPressureCritical uint32 = 4
)

// wireMemory mirrors the worker's LLMTUIMemory allocator counters in bytes.
type wireMemory struct {
	Active int64 `json:"active"`
	Peak   int64 `json:"peak"`
	Cache  int64 `json:"cache"`
}

// systemMemorySnapshot captures host physical memory and OS VM pressure.
type systemMemorySnapshot struct {
	TotalBytes    uint64
	PressureLevel uint32
}

// readSystemMemory probes host RAM and OS VM pressure. Replaced in tests.
var readSystemMemory = defaultReadSystemMemory

type memoryAction uint8

const (
	memoryActionOK memoryAction = iota
	memoryActionWarn
	memoryActionRecycle
)

type memoryAssessment struct {
	Action memoryAction
	Note   string
}

// assessMemoryPressure evaluates the worker's reported MLX allocator counters
// against host physical RAM and OS VM pressure. Thresholds stay quiet for
// small models on a busy desktop, warn when MLX occupies most of unified
// memory, and recycle the worker when critical pressure risks swapping or
// freezing the machine.
func assessMemoryPressure(mem wireMemory, sys systemMemorySnapshot) memoryAssessment {
	active := max(mem.Active, 0)
	peak := max(mem.Peak, 0)
	cache := max(mem.Cache, 0)
	used := active + cache

	var total int64
	if sys.TotalBytes <= math.MaxInt64 {
		total = int64(sys.TotalBytes)
	}

	if sys.PressureLevel >= vmPressureCritical {
		return memoryAssessment{
			Action: memoryActionRecycle,
			Note: fmt.Sprintf(
				"system memory pressure is critical (MLX active %s, cache %s) — stopped MLX worker to release GPU memory; next turn will restart it",
				formatBytes(active), formatBytes(cache),
			),
		}
	}
	if total > 0 && ratioAtLeast(used, total, 80) {
		return memoryAssessment{
			Action: memoryActionRecycle,
			Note: fmt.Sprintf(
				"MLX memory critical (%s of %s RAM: active %s, cache %s) — stopped MLX worker to release GPU memory; next turn will restart it",
				formatBytes(used), formatBytes(total), formatBytes(active), formatBytes(cache),
			),
		}
	}
	if total > 0 && sys.PressureLevel >= vmPressureWarn && (ratioAtLeast(used, total, 65) || ratioAtLeast(cache, total, 20)) {
		return memoryAssessment{
			Action: memoryActionRecycle,
			Note: fmt.Sprintf(
				"MLX memory high under system memory pressure (%s of %s RAM: active %s, cache %s) — stopped MLX worker to release GPU memory; next turn will restart it",
				formatBytes(used), formatBytes(total), formatBytes(active), formatBytes(cache),
			),
		}
	}
	if total > 0 && (ratioAtLeast(used, total, 65) || (sys.PressureLevel >= vmPressureWarn && ratioAtLeast(used, total, 50))) {
		return memoryAssessment{
			Action: memoryActionWarn,
			Note: fmt.Sprintf(
				"MLX memory high (%s of %s RAM: active %s, peak %s, cache %s) — consider lowering context_size if memory gets tight",
				formatBytes(used), formatBytes(total), formatBytes(active), formatBytes(peak), formatBytes(cache),
			),
		}
	}
	return memoryAssessment{Action: memoryActionOK}
}

// ratioAtLeast reports whether part/whole >= pct/100 without overflowing int64.
func ratioAtLeast(part, whole, pct int64) bool {
	if whole <= 0 || part <= 0 {
		return false
	}
	return float64(part)/float64(whole) >= float64(pct)/100.0
}

func formatBytes(b int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case b >= gib:
		return fmt.Sprintf("%.1f GiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.1f KiB", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

// looksLikeOOM recognizes common macOS/Metal/MLX out-of-memory worker
// failures (including jetsam/OOM SIGKILL) so errors carry actionable advice.
func looksLikeOOM(msg string) bool {
	lower := strings.ToLower(msg)
	for _, needle := range []string{
		"signal: killed",
		"out of memory",
		"insufficient memory",
		"kiogpucommandbuffer",
		"failed to allocate",
		"cannot allocate",
		"memory limit",
		"wired memory",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}
