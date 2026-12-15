package checkpoint

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeSafetensors writes a header-only safetensors file naming the tensors.
func writeSafetensors(t *testing.T, path string, names ...string) {
	t.Helper()
	header := map[string]any{"__metadata__": map[string]string{"format": "mlx"}}
	for _, n := range names {
		header[n] = map[string]any{"dtype": "U32", "shape": []int{1, 1}, "data_offsets": []int{0, 4}}
	}
	data, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 8, 8+len(data)+4)
	binary.LittleEndian.PutUint64(buf, uint64(len(data)))
	buf = append(append(buf, data...), 0, 0, 0, 0)
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeConfig(t *testing.T, dir, config string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckUniformQuantization(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		wantErr string
	}{
		{"uniform", `{"quantization":{"group_size":64,"bits":4}}`, ""},
		{"unquantized", `{"architectures":["X"]}`, ""},
		{"override equal to global", `{"quantization":{"group_size":64,"bits":4,"m.layers.0.mlp":{"group_size":64,"bits":4}}}`, ""},
		{"bits override", `{"quantization":{"group_size":64,"bits":4,"mode":"affine","m.layers.1.mlp":{"group_size":64,"bits":8},"m.layers.0.mlp":{"group_size":64,"bits":8}}}`, `2 modules override the global 4-bit/group 64 quantization (for example "m.layers.0.mlp")`},
		{"group override in text_config", `{"text_config":{"quantization":{"group_size":64,"bits":4,"m.x":{"group_size":32,"bits":4}}}}`, "1 modules override"},
		{"conflicting bits between blocks", `{"quantization":{"group_size":64,"bits":4},"quantization_config":{"group_size":64,"bits":8}}`, "conflicting quantization metadata"},
		{"conflicting mode between blocks", `{"quantization":{"group_size":64,"bits":4,"mode":"affine"},"text_config":{"quantization":{"group_size":64,"bits":4,"mode":"mxfp4"}}}`, "conflicting quantization metadata"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeConfig(t, dir, tt.config)
			err := CheckUniformQuantization(dir)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestNormalizeAffineMode(t *testing.T) {
	affine := []string{"l.weight", "l.scales", "l.biases", "e.weight"}
	tests := []struct {
		name       string
		config     string
		tensors    []string
		wantStaged bool
		wantErr    string
	}{
		{"mode present is untouched", `{"quantization":{"group_size":64,"bits":4,"mode":"affine"}}`, affine, false, ""},
		{"unquantized is untouched", `{"architectures":["X"]}`, []string{"e.weight"}, false, ""},
		{"missing mode with affine layout is staged", `{"quantization":{"group_size":64,"bits":4},"quantization_config":{"group_size":64,"bits":4}}`, affine, true, ""},
		{"missing mode without biases is refused", `{"quantization":{"group_size":32,"bits":4}}`, []string{"l.weight", "l.scales"}, false, "refusing to guess"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source, store := t.TempDir(), t.TempDir()
			writeConfig(t, source, tt.config)
			writeSafetensors(t, filepath.Join(source, "model.safetensors"), tt.tensors...)
			if err := os.WriteFile(filepath.Join(source, "tokenizer.json"), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(filepath.Join(source, "config.json"))

			dir, normalized, cleanup, err := NormalizeAffineMode(store, source)
			defer cleanup()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			after, _ := os.ReadFile(filepath.Join(source, "config.json"))
			if string(before) != string(after) {
				t.Fatal("source config.json was modified")
			}
			if !tt.wantStaged {
				if dir != source || len(normalized) != 0 {
					t.Fatalf("dir=%q normalized=%v, want the untouched source", dir, normalized)
				}
				return
			}
			if dir == source || !strings.HasPrefix(dir, store) {
				t.Fatalf("staging dir %q is not inside the store %q", dir, store)
			}
			var cfg struct {
				Quantization       map[string]any `json:"quantization"`
				QuantizationConfig map[string]any `json:"quantization_config"`
			}
			data, err := os.ReadFile(filepath.Join(dir, "config.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &cfg); err != nil {
				t.Fatal(err)
			}
			if cfg.Quantization["mode"] != "affine" || cfg.QuantizationConfig["mode"] != "affine" {
				t.Fatalf("staged config not normalized: %s", data)
			}
			if target, err := os.Readlink(filepath.Join(dir, "model.safetensors")); err != nil || target != filepath.Join(source, "model.safetensors") {
				t.Fatalf("weights not linked to the source: %q, %v", target, err)
			}
			if len(normalized) != 2 {
				t.Fatalf("normalized = %v", normalized)
			}
			cleanup()
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("staging dir survived cleanup: %v", err)
			}
		})
	}
}

func TestNormalizeAffineModeNestedAndConflictsAndMultiShard(t *testing.T) {
	t.Run("text_config.quantization without top-level quantization", func(t *testing.T) {
		source, store := t.TempDir(), t.TempDir()
		writeConfig(t, source, `{"architectures":["VLM"],"text_config":{"quantization":{"bits":4,"group_size":64}}}`)
		writeSafetensors(t, filepath.Join(source, "model-00001-of-00002.safetensors"), "l0.weight", "l0.scales")
		writeSafetensors(t, filepath.Join(source, "model-00002-of-00002.safetensors"), "l0.biases", "e.weight")

		dir, normalized, cleanup, err := NormalizeAffineMode(store, source)
		defer cleanup()
		if err != nil {
			t.Fatalf("NormalizeAffineMode: %v", err)
		}
		if len(normalized) != 1 || normalized[0] != "text_config.quantization.mode=affine" {
			t.Fatalf("normalized = %v", normalized)
		}
		var cfg struct {
			TextConfig struct {
				Quantization map[string]any `json:"quantization"`
			} `json:"text_config"`
		}
		data, err := os.ReadFile(filepath.Join(dir, "config.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.TextConfig.Quantization["mode"] != "affine" {
			t.Fatalf("text_config.quantization = %+v", cfg.TextConfig.Quantization)
		}
	})

	t.Run("quantization_config only without top-level quantization", func(t *testing.T) {
		source, store := t.TempDir(), t.TempDir()
		writeConfig(t, source, `{"quantization_config":{"bits":4,"group_size":64}}`)
		writeSafetensors(t, filepath.Join(source, "model.safetensors"), "l.weight", "l.scales", "l.biases")

		dir, normalized, cleanup, err := NormalizeAffineMode(store, source)
		defer cleanup()
		if err != nil {
			t.Fatalf("NormalizeAffineMode: %v", err)
		}
		if len(normalized) != 1 || normalized[0] != "quantization_config.mode=affine" {
			t.Fatalf("normalized = %v", normalized)
		}
		if dir == source {
			t.Fatal("expected staged directory")
		}
	})

	t.Run("conflicting explicit non-affine mode refuses to guess", func(t *testing.T) {
		source, store := t.TempDir(), t.TempDir()
		writeConfig(t, source, `{"quantization":{"bits":4,"group_size":64},"quantization_config":{"bits":4,"group_size":64,"mode":"mxfp4"}}`)
		writeSafetensors(t, filepath.Join(source, "model.safetensors"), "l.weight", "l.scales", "l.biases")

		if _, _, cleanup, err := NormalizeAffineMode(store, source); err == nil || !strings.Contains(err.Error(), "conflicting quantization metadata") {
			cleanup()
			t.Fatalf("err = %v, want conflicting quantization metadata", err)
		}
	})
}
