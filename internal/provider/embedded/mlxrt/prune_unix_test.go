//go:build !windows

package mlxrt

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeBlob(t *testing.T, store, content string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(content))
	hexStr := hex.EncodeToString(sum[:])
	blobs := filepath.Join(store, "blobs")
	if err := os.MkdirAll(blobs, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blobs, "sha256-"+hexStr), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return "sha256:" + hexStr
}

func writeManifest(t *testing.T, store, name, cfgDigest string, layerDigests ...string) {
	t.Helper()
	dir := filepath.Join(store, "manifests-v2", "ollama.com", "library", name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	m := map[string]any{
		"schemaVersion": 2,
		"config":        map[string]any{"digest": cfgDigest},
		"layers": func() []map[string]any {
			out := make([]map[string]any, len(layerDigests))
			for i, d := range layerDigests {
				out[i] = map[string]any{"digest": d}
			}
			return out
		}(),
	}
	data, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, "latest"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPruneStorePreservesSharedAndReferencedBlobs(t *testing.T) {
	store := t.TempDir()
	shared := writeBlob(t, store, "shared-weights")
	cfg1 := writeBlob(t, store, "cfg1")
	w1 := writeBlob(t, store, "w1")
	cfg2 := writeBlob(t, store, "cfg2")
	w2 := writeBlob(t, store, "w2")
	orphan := writeBlob(t, store, "stale-orphan-weights")
	orphanName := "sha256-" + strings.TrimPrefix(orphan, "sha256:")

	// Unrelated file in blobs must be skipped, never deleted.
	if err := os.WriteFile(filepath.Join(store, "blobs", "README.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	writeManifest(t, store, "model-a", cfg1, shared, w1)
	writeManifest(t, store, "model-b", cfg2, shared, w2)
	if err := WriteSidecar(store, Sidecar{Version: SidecarVersion, Name: "model-a", Source: "/tmp/a"}); err != nil {
		t.Fatal(err)
	}

	// Dry-run identifies the orphan without deleting it.
	dry, err := PruneStore(store, false)
	if err != nil {
		t.Fatalf("dry-run PruneStore: %v", err)
	}
	if !dry.DryRun || dry.ManifestCount != 2 || dry.SidecarCount != 1 || dry.ReferencedBlobs != 5 {
		t.Fatalf("dry report = %+v", dry)
	}
	if len(dry.Unreferenced) != 1 || dry.Unreferenced[0].Name != orphanName || dry.ReclaimableSize != int64(len("stale-orphan-weights")) {
		t.Fatalf("unreferenced = %+v", dry.Unreferenced)
	}
	if len(dry.SkippedEntries) != 1 || dry.SkippedEntries[0] != "README.txt" {
		t.Fatalf("skipped = %v", dry.SkippedEntries)
	}
	if _, err := os.Stat(filepath.Join(store, "blobs", orphanName)); err != nil {
		t.Fatalf("dry-run deleted orphan: %v", err)
	}

	// Apply removes ONLY the orphan and leaves all shared/referenced/unrelated files intact.
	applied, err := PruneStore(store, true)
	if err != nil {
		t.Fatalf("apply PruneStore: %v", err)
	}
	if applied.DeletedBlobs != 1 || applied.ReclaimedSize != int64(len("stale-orphan-weights")) {
		t.Fatalf("applied = %+v", applied)
	}
	if _, err := os.Stat(filepath.Join(store, "blobs", orphanName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan still exists after apply: %v", err)
	}
	for _, keep := range []string{shared, cfg1, w1, cfg2, w2} {
		name := "sha256-" + strings.TrimPrefix(keep, "sha256:")
		if _, err := os.Stat(filepath.Join(store, "blobs", name)); err != nil {
			t.Fatalf("referenced blob %s missing after prune: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(store, "blobs", "README.txt")); err != nil {
		t.Fatalf("unrelated file removed: %v", err)
	}
}

func TestPruneStoreFailsClosedOnUnsafeStates(t *testing.T) {
	t.Run("active worker or import lock blocks apply", func(t *testing.T) {
		store := t.TempDir()
		orphan := writeBlob(t, store, "orphan")
		orphanName := "sha256-" + strings.TrimPrefix(orphan, "sha256:")

		lock, err := acquireStoreLock(store, false)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.release()

		dry, err := PruneStore(store, false)
		if err != nil || !dry.StoreBusy {
			t.Fatalf("dry-run under shared lock: rep=%+v err=%v", dry, err)
		}
		if _, err := PruneStore(store, true); !errors.Is(err, ErrStoreBusy) {
			t.Fatalf("apply under shared lock err = %v, want ErrStoreBusy", err)
		}
		if _, err := os.Stat(filepath.Join(store, "blobs", orphanName)); err != nil {
			t.Fatal("blob deleted despite busy lock")
		}
	})

	t.Run("interrupted import staging directory blocks prune", func(t *testing.T) {
		store := t.TempDir()
		writeBlob(t, store, "orphan")
		if err := os.Mkdir(filepath.Join(store, ".import-12345"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := PruneStore(store, true); err == nil || !strings.Contains(err.Error(), "staging directory") {
			t.Fatalf("err = %v, want staging directory refusal", err)
		}
	})

	t.Run("corrupt manifest fails closed", func(t *testing.T) {
		store := t.TempDir()
		writeBlob(t, store, "orphan")
		mdir := filepath.Join(store, "manifests-v2", "ollama.com", "library", "broken")
		if err := os.MkdirAll(mdir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mdir, "latest"), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := PruneStore(store, true); err == nil || !strings.Contains(err.Error(), "corrupt manifest") {
			t.Fatalf("err = %v, want corrupt manifest refusal", err)
		}
	})

	t.Run("corrupt sidecar fails closed", func(t *testing.T) {
		store := t.TempDir()
		writeBlob(t, store, "orphan")
		sdir := filepath.Join(store, importsDir)
		if err := os.MkdirAll(sdir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sdir, "bad.json"), []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := PruneStore(store, true); err == nil || !strings.Contains(err.Error(), "sidecar") {
			t.Fatalf("err = %v, want sidecar refusal", err)
		}
	})

	t.Run("symlink inside blobs fails closed", func(t *testing.T) {
		store := t.TempDir()
		writeBlob(t, store, "orphan")
		if err := os.Symlink("/etc/hosts", filepath.Join(store, "blobs", "sha256-"+strings.Repeat("a", 64))); err != nil {
			t.Fatal(err)
		}
		if _, err := PruneStore(store, true); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("err = %v, want symlink refusal", err)
		}
	})

	t.Run("manifest symlink escaping blobs fails closed", func(t *testing.T) {
		store := t.TempDir()
		writeBlob(t, store, "orphan")
		mdir := filepath.Join(store, "manifests-v2", "ollama.com", "library", "evil")
		if err := os.MkdirAll(mdir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/etc/hosts", filepath.Join(mdir, "latest")); err != nil {
			t.Fatal(err)
		}
		if _, err := PruneStore(store, true); err == nil || !strings.Contains(err.Error(), "absolute target") {
			t.Fatalf("err = %v, want absolute target refusal", err)
		}
	})

	t.Run("dangling manifest symlink fails closed", func(t *testing.T) {
		store := t.TempDir()
		writeBlob(t, store, "orphan")
		mdir := filepath.Join(store, "manifests-v2", "ollama.com", "library", "dangling")
		if err := os.MkdirAll(mdir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../../../blobs/sha256-"+strings.Repeat("b", 64), filepath.Join(mdir, "latest")); err != nil {
			t.Fatal(err)
		}
		if _, err := PruneStore(store, true); err == nil || !strings.Contains(err.Error(), "target missing") {
			t.Fatalf("err = %v, want target missing refusal", err)
		}
	})
}

func TestPruneStoreSupportsManifestV2BlobSymlinks(t *testing.T) {
	store := t.TempDir()
	cfg := writeBlob(t, store, "cfg")
	layer := writeBlob(t, store, "tensor-weights")
	orphan := writeBlob(t, store, "orphan-blob")
	orphanName := "sha256-" + strings.TrimPrefix(orphan, "sha256:")

	// Ollama's manifests-v2 stores the manifest JSON itself as a blob and
	// symlinks manifests-v2/ollama.com/library/<name>/latest -> ../../../../blobs/sha256-<hex>.
	mJSON, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"config":        map[string]any{"digest": cfg},
		"layers":        []map[string]any{{"digest": layer}},
	})
	manifestDigest := writeBlob(t, store, string(mJSON))
	manifestBlobName := "sha256-" + strings.TrimPrefix(manifestDigest, "sha256:")

	mdir := filepath.Join(store, "manifests-v2", "ollama.com", "library", "llmtui-demo")
	if err := os.MkdirAll(mdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", "..", "..", "blobs", manifestBlobName), filepath.Join(mdir, "latest")); err != nil {
		t.Fatal(err)
	}

	rep, err := PruneStore(store, true)
	if err != nil {
		t.Fatalf("PruneStore(manifests-v2 symlink): %v", err)
	}
	// Manifest blob + config blob + layer blob = 3 referenced blobs; only orphan deleted.
	if rep.ManifestCount != 1 || rep.ReferencedBlobs != 3 || rep.DeletedBlobs != 1 {
		t.Fatalf("report = %+v", rep)
	}
	if _, err := os.Stat(filepath.Join(store, "blobs", manifestBlobName)); err != nil {
		t.Fatalf("manifest blob was wrongly pruned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(store, "blobs", orphanName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan still exists: %v", err)
	}
}
