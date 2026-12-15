//go:build !darwin

package mlxrt

func defaultReadSystemMemory() systemMemorySnapshot {
	return systemMemorySnapshot{}
}
