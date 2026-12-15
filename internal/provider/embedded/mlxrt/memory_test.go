package mlxrt

import (
	"strings"
	"testing"
)

func TestAssessMemoryPressure(t *testing.T) {
	const gib = 1 << 30
	sys32 := func(level uint32) systemMemorySnapshot {
		return systemMemorySnapshot{TotalBytes: 32 * gib, PressureLevel: level}
	}

	cases := []struct {
		name     string
		mem      wireMemory
		sys      systemMemorySnapshot
		want     memoryAction
		wantNote string
	}{
		{
			name: "small model under normal pressure",
			mem:  wireMemory{Active: 2 * gib, Peak: 3 * gib, Cache: 100 << 20},
			sys:  sys32(vmPressureNormal),
			want: memoryActionOK,
		},
		{
			name: "small model stays quiet under desktop warn pressure",
			mem:  wireMemory{Active: 3 * gib, Peak: 3 * gib, Cache: 1 << 20},
			sys:  sys32(vmPressureWarn),
			want: memoryActionOK,
		},
		{
			name:     "high MLX ratio warns under normal pressure",
			mem:      wireMemory{Active: 21 * gib, Peak: 22 * gib, Cache: 1 * gib},
			sys:      sys32(vmPressureNormal),
			want:     memoryActionWarn,
			wantNote: "lowering context_size",
		},
		{
			name:     "elevated MLX ratio warns under OS warn pressure",
			mem:      wireMemory{Active: 16 * gib, Peak: 17 * gib, Cache: 1 * gib},
			sys:      sys32(vmPressureWarn),
			want:     memoryActionWarn,
			wantNote: "MLX memory high",
		},
		{
			name:     "large MLX cache recycles under OS warn pressure",
			mem:      wireMemory{Active: 4 * gib, Peak: 12 * gib, Cache: 7 * gib},
			sys:      sys32(vmPressureWarn),
			want:     memoryActionRecycle,
			wantNote: "stopped MLX worker",
		},
		{
			name:     "high MLX usage recycles under OS warn pressure",
			mem:      wireMemory{Active: 21 * gib, Peak: 22 * gib, Cache: 1 * gib},
			sys:      sys32(vmPressureWarn),
			want:     memoryActionRecycle,
			wantNote: "stopped MLX worker",
		},
		{
			name:     "critical MLX ratio recycles regardless of OS pressure",
			mem:      wireMemory{Active: 25 * gib, Peak: 26 * gib, Cache: 2 * gib},
			sys:      sys32(vmPressureNormal),
			want:     memoryActionRecycle,
			wantNote: "MLX memory critical",
		},
		{
			name:     "critical OS VM pressure always recycles",
			mem:      wireMemory{Active: 2 * gib, Peak: 3 * gib, Cache: 0},
			sys:      sys32(vmPressureCritical),
			want:     memoryActionRecycle,
			wantNote: "system memory pressure is critical",
		},
		{
			name: "unknown total memory without critical pressure stays quiet",
			mem:  wireMemory{Active: 8 * gib, Peak: 8 * gib, Cache: 1 * gib},
			sys:  systemMemorySnapshot{},
			want: memoryActionOK,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := assessMemoryPressure(tc.mem, tc.sys)
			if got.Action != tc.want {
				t.Fatalf("action = %v, want %v (note=%q)", got.Action, tc.want, got.Note)
			}
			if tc.wantNote != "" && !strings.Contains(got.Note, tc.wantNote) {
				t.Fatalf("note = %q, want substring %q", got.Note, tc.wantNote)
			}
		})
	}
}

func TestLooksLikeOOM(t *testing.T) {
	for _, msg := range []string{
		"MLX worker exited unexpectedly (signal: killed)",
		"Metal error: kIOGPUCommandBufferCallbackErrorOutOfMemory",
		"failed to allocate buffer of size 4294967296",
		"insufficient memory for wired memory pool",
	} {
		if !looksLikeOOM(msg) {
			t.Errorf("looksLikeOOM(%q) = false, want true", msg)
		}
	}
	for _, msg := range []string{
		"syntax error in prompt",
		"exit status 1: unknown parser",
	} {
		if looksLikeOOM(msg) {
			t.Errorf("looksLikeOOM(%q) = true, want false", msg)
		}
	}
}

func TestFormatBytes(t *testing.T) {
	if got := formatBytes(2684354560); got != "2.5 GiB" {
		t.Fatalf("formatBytes = %q, want 2.5 GiB", got)
	}
	if got := formatBytes(512 << 20); got != "512.0 MiB" {
		t.Fatalf("formatBytes = %q, want 512.0 MiB", got)
	}
	if got := formatBytes(500); got != "500 B" {
		t.Fatalf("formatBytes = %q, want 500 B", got)
	}
}
