package mlxrt

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var blobNamePattern = regexp.MustCompile(`^sha256-[0-9a-f]{64}$`)

// PruneCandidate describes one unreferenced blob inside <store>/blobs/.
type PruneCandidate struct {
	Name string
	Size int64
}

// PruneReport summarizes one `llmtui mlx prune` inspection or deletion pass.
type PruneReport struct {
	StoreDir        string
	DryRun          bool
	StoreBusy       bool
	ManifestCount   int
	SidecarCount    int
	ReferencedBlobs int
	Unreferenced    []PruneCandidate
	SkippedEntries  []string
	ReclaimableSize int64
	DeletedBlobs    int
	ReclaimedSize   int64
}

type ociManifest struct {
	Config struct {
		Digest string `json:"digest"`
	} `json:"config"`
	Layers []struct {
		Digest string `json:"digest"`
	} `json:"layers"`
}

// PruneStore inspects llmtui's private MLX store for unreferenced tensor/config
// blobs and, only when apply is true, deletes them under an exclusive store
// lock. Any corrupt manifest/sidecar, active worker/import, staging directory,
// or unexpected symlink causes PruneStore to fail closed without deleting
// anything (Audit F-10).
func PruneStore(storeDir string, apply bool) (PruneReport, error) {
	report := PruneReport{StoreDir: storeDir, DryRun: !apply}
	if storeDir == "" {
		return report, errors.New("MLX store directory is required")
	}
	absStore, err := filepath.Abs(storeDir)
	if err != nil {
		return report, err
	}
	report.StoreDir = absStore

	info, err := os.Lstat(absStore)
	if errors.Is(err, os.ErrNotExist) {
		return report, nil
	}
	if err != nil {
		return report, fmt.Errorf("stat MLX store: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return report, fmt.Errorf("MLX store %q must be a real directory (not a symlink or file)", absStore)
	}

	// Acquire exclusive lock for apply; for dry-run, probe lock availability so
	// we can warn if a worker or import is active without failing inspection.
	lock, lockErr := acquireStoreLock(absStore, true)
	if lockErr != nil {
		if apply {
			return report, fmt.Errorf("refusing to prune MLX store: %w", lockErr)
		}
		if errors.Is(lockErr, ErrStoreBusy) {
			report.StoreBusy = true
		} else {
			return report, lockErr
		}
	}
	if lock != nil {
		defer lock.release()
	}

	// Refuse pruning if an import staging directory (.import-*) exists.
	topEntries, err := os.ReadDir(absStore)
	if err != nil {
		return report, fmt.Errorf("read MLX store: %w", err)
	}
	for _, e := range topEntries {
		if strings.HasPrefix(e.Name(), ".import-") {
			return report, fmt.Errorf("refusing to prune MLX store: staging directory %q exists (an import may be in progress or interrupted)", e.Name())
		}
	}

	// Validate all sidecars (fail closed on corrupt metadata).
	sideDir := filepath.Join(absStore, importsDir)
	if sideEntries, err := os.ReadDir(sideDir); err == nil {
		for _, e := range sideEntries {
			if !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			p := filepath.Join(sideDir, e.Name())
			si, lerr := os.Lstat(p)
			if lerr != nil {
				return report, fmt.Errorf("stat sidecar %s: %w", e.Name(), lerr)
			}
			if si.Mode()&os.ModeSymlink != 0 || !si.Mode().IsRegular() {
				return report, fmt.Errorf("refusing to prune: sidecar %s is not a regular file", e.Name())
			}
			data, rerr := os.ReadFile(p)
			if rerr != nil {
				return report, fmt.Errorf("read sidecar %s: %w", e.Name(), rerr)
			}
			var s Sidecar
			if uerr := json.Unmarshal(data, &s); uerr != nil || s.Version != SidecarVersion || s.Name == "" {
				return report, fmt.Errorf("refusing to prune: sidecar %s is unreadable or unsupported", e.Name())
			}
			report.SidecarCount++
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return report, fmt.Errorf("read MLX sidecars: %w", err)
	}

	// Collect every blob digest referenced by manifests-v2 and manifests.
	// Ollama's manifests-v2 stores tag refs as relative symlinks pointing to
	// <store>/blobs/sha256-<hex>; those target blobs are valid manifests AND
	// must themselves be marked referenced so pruning never deletes them.
	// Any symlink that is absolute, escapes <store>/blobs/, points to a
	// non-blob or non-regular file, or is a symlinked directory fails closed.
	blobsDir := filepath.Join(absStore, "blobs")
	referenced := map[string]bool{}
	for _, mRoot := range []string{"manifests-v2", "manifests"} {
		rootPath := filepath.Join(absStore, mRoot)
		if rootInfo, statErr := os.Lstat(rootPath); errors.Is(statErr, os.ErrNotExist) {
			continue
		} else if statErr != nil {
			return report, fmt.Errorf("stat %s: %w", mRoot, statErr)
		} else if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
			return report, fmt.Errorf("refusing to prune: %s must be a real directory", mRoot)
		}
		err := filepath.WalkDir(rootPath, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			readPath := path
			if d.Type()&os.ModeSymlink != 0 {
				linkTarget, rerr := os.Readlink(path)
				if rerr != nil {
					return fmt.Errorf("refusing to prune: read manifest symlink %s: %w", path, rerr)
				}
				if filepath.IsAbs(linkTarget) {
					return fmt.Errorf("refusing to prune: manifest symlink %s uses absolute target %q", path, linkTarget)
				}
				resolved := filepath.Clean(filepath.Join(filepath.Dir(path), linkTarget))
				if filepath.Dir(resolved) != blobsDir || !blobNamePattern.MatchString(filepath.Base(resolved)) {
					return fmt.Errorf("refusing to prune: manifest symlink %s escapes blobs directory (%q)", path, linkTarget)
				}
				ti, lerr := os.Lstat(resolved)
				if lerr != nil {
					return fmt.Errorf("refusing to prune: manifest symlink %s target missing: %w", path, lerr)
				}
				if ti.Mode()&os.ModeSymlink != 0 || !ti.Mode().IsRegular() {
					return fmt.Errorf("refusing to prune: manifest symlink %s target is not a regular blob file", path)
				}
				referenced[filepath.Base(resolved)] = true
				readPath = resolved
			} else if d.IsDir() {
				return nil
			}
			data, rerr := os.ReadFile(readPath)
			if rerr != nil {
				return fmt.Errorf("read manifest %s: %w", path, rerr)
			}
			var m ociManifest
			if uerr := json.Unmarshal(data, &m); uerr != nil {
				return fmt.Errorf("refusing to prune: corrupt manifest %s: %w", path, uerr)
			}
			if m.Config.Digest == "" && len(m.Layers) == 0 {
				return fmt.Errorf("refusing to prune: manifest %s has no config or layers", path)
			}
			addDigest := func(d string) error {
				if d == "" {
					return nil
				}
				hexPart, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(d)), "sha256:")
				if !ok || !blobNamePattern.MatchString("sha256-"+hexPart) {
					return fmt.Errorf("refusing to prune: manifest %s contains invalid digest %q", path, d)
				}
				referenced["sha256-"+hexPart] = true
				return nil
			}
			if err := addDigest(m.Config.Digest); err != nil {
				return err
			}
			for _, layer := range m.Layers {
				if err := addDigest(layer.Digest); err != nil {
					return err
				}
			}
			report.ManifestCount++
			return nil
		})
		if err != nil {
			return report, err
		}
	}
	report.ReferencedBlobs = len(referenced)

	// Inspect <store>/blobs/ non-recursively.
	blobEntries, err := os.ReadDir(blobsDir)
	if errors.Is(err, os.ErrNotExist) {
		return report, nil
	}
	if err != nil {
		return report, fmt.Errorf("read MLX blobs directory: %w", err)
	}
	for _, e := range blobEntries {
		name := e.Name()
		p := filepath.Join(blobsDir, name)
		bi, lerr := os.Lstat(p)
		if lerr != nil {
			return report, fmt.Errorf("stat blob %s: %w", name, lerr)
		}
		if bi.Mode()&os.ModeSymlink != 0 {
			return report, fmt.Errorf("refusing to prune: blobs directory contains disallowed symlink %s", name)
		}
		if !bi.Mode().IsRegular() || !blobNamePattern.MatchString(name) {
			report.SkippedEntries = append(report.SkippedEntries, name)
			continue
		}
		if referenced[name] {
			continue
		}
		report.Unreferenced = append(report.Unreferenced, PruneCandidate{Name: name, Size: bi.Size()})
		report.ReclaimableSize += bi.Size()
	}
	sort.Slice(report.Unreferenced, func(i, j int) bool { return report.Unreferenced[i].Name < report.Unreferenced[j].Name })
	sort.Strings(report.SkippedEntries)

	if !apply {
		return report, nil
	}
	for _, c := range report.Unreferenced {
		target := filepath.Join(blobsDir, c.Name)
		if err := os.Remove(target); err != nil {
			return report, fmt.Errorf("remove unreferenced blob %s: %w", c.Name, err)
		}
		report.DeletedBlobs++
		report.ReclaimedSize += c.Size
	}
	return report, nil
}
