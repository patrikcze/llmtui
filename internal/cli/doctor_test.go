package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/patrikcze/llmtui/internal/config"
	"github.com/patrikcze/llmtui/internal/personalapps"
	"github.com/patrikcze/llmtui/internal/provider/embedded/mlxrt"
)

func writeDoctorConfig(t *testing.T, extra string) string {
	t.Helper()
	isolateDoctorEnvironment(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	data := "default_provider: mock\ndefault_model: demo-model\nproviders:\n  mock:\n    type: mock\n    default_model: demo-model\n" + extra
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func isolateDoctorEnvironment(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))
	t.Setenv("APPDATA", filepath.Join(root, "appdata"))
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "localappdata"))
	t.Chdir(root)
}

func runDoctor(t *testing.T, configPath string) string {
	t.Helper()
	cmd := newRootCmd("test", "test", "test", func(*Root, string, bool) error {
		t.Fatal("doctor must not launch chat")
		return nil
	})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--config", configPath, "doctor"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("doctor: %v", err)
	}
	return out.String()
}

func TestDoctorReportsSkillsDisabled(t *testing.T) {
	path := writeDoctorConfig(t, "skills:\n  enabled: false\n")
	out := runDoctor(t, path)
	if !strings.Contains(out, "skills") || !strings.Contains(out, "skills are disabled") {
		t.Fatalf("doctor output missing disabled-skills line:\n%s", out)
	}
}

func TestDoctorReportsDiscoveredSkillsAndPlugins(t *testing.T) {
	pluginDir := t.TempDir()
	root := filepath.Join(pluginDir, "jira-tools")
	skillDir := filepath.Join(root, "skills", "worklog")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillDoc := "---\nschema_version: 1\nid: worklog\nname: worklog\nversion: 1.0.0\ndescription: Prepare a worklog.\n---\nDo it.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := "schema_version: 1\nid: jira-tools\nname: Jira Tools\nversion: 1.0.0\ndescription: Jira skills.\nskills:\n  - path: skills/worklog/SKILL.md\n"
	if err := os.WriteFile(filepath.Join(root, "plugin.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	extra := "skills:\n  enabled: true\n  expose_catalog_to_model: true\nplugins:\n  paths:\n    - " + pluginDir + "\n  enabled:\n    - jira-tools\n"
	path := writeDoctorConfig(t, extra)
	out := runDoctor(t, path)

	for _, want := range []string{
		"skills",
		"1 skill(s) discovered",
		"1 plugin(s) discovered, 1 enabled",
		"catalog exposed to tool-capable models",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output missing %q:\n%s", want, out)
		}
	}
}

func TestDoctorReportsInvalidPluginManifest(t *testing.T) {
	pluginDir := t.TempDir()
	root := filepath.Join(pluginDir, "broken")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	// Missing required "description" field.
	manifest := "schema_version: 1\nid: broken\nname: Broken\nversion: 1.0.0\n"
	if err := os.WriteFile(filepath.Join(root, "plugin.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	extra := "skills:\n  enabled: true\nplugins:\n  paths:\n    - " + pluginDir + "\n"
	path := writeDoctorConfig(t, extra)
	out := runDoctor(t, path)

	if !strings.Contains(out, "1 plugin(s) have an invalid manifest") {
		t.Errorf("doctor output missing invalid-manifest warning:\n%s", out)
	}
}

func TestDoctorReportsMissingCalendarHelperWithoutLaunchingIt(t *testing.T) {
	lines := personalAppsDoctorLinesFor("darwin", config.PersonalAppsConfig{
		Enabled:  true,
		Mail:     config.PersonalAppsMailConfig{Enabled: true, AllowedAccounts: []string{"acct-1"}},
		Calendar: config.PersonalAppsCalendarConfig{Enabled: true, AllowedCalendars: []string{"cal-1"}, HelperPath: "/does/not/exist"},
	}, func(string) personalapps.CalendarHelperStatus {
		return personalapps.CalendarHelperStatus{Code: "missing_helper", Message: "the configured calendar helper does not exist"}
	})
	out := strings.Join(lines, "\n")
	for _, want := range []string{
		"personal apps",
		"personal apps enabled",
		"Calendar: the configured calendar helper does not exist",
		"Calendar permission is not probed by doctor",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output missing %q:\n%s", want, out)
		}
	}
}

func TestDoctorReportsMLXEngineWorkerAndImport(t *testing.T) {
	root := t.TempDir()
	rtDir := filepath.Join(root, "runtime")
	storeDir := filepath.Join(root, "store")
	modelDir := filepath.Join(root, "Qwen3-4B-MLX")
	for _, d := range []string{filepath.Join(rtDir, "lib"), storeDir, modelDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	workerBytes := []byte("fake-worker")
	libBytes := []byte("fake-lib")
	if err := os.WriteFile(filepath.Join(rtDir, mlxrt.WorkerName), workerBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rtDir, "lib", "libmlxc.dylib"), libBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	wSum := sha256.Sum256(workerBytes)
	lSum := sha256.Sum256(libBytes)
	sumsContent := fmt.Sprintf("%s  ./%s\n%s  ./lib/libmlxc.dylib\n",
		hex.EncodeToString(wSum[:]), mlxrt.WorkerName, hex.EncodeToString(lSum[:]))
	if err := os.WriteFile(filepath.Join(rtDir, mlxrt.SumsName), []byte(sumsContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "config.json"), []byte(`{"architectures":["Qwen3ForCausalLM"]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	sums, err := mlxrt.VerifyRuntime(rtDir)
	if err != nil {
		t.Fatalf("VerifyRuntime: %v", err)
	}
	files, err := mlxrt.SnapshotSource(modelDir)
	if err != nil {
		t.Fatalf("SnapshotSource: %v", err)
	}
	side := mlxrt.Sidecar{
		Version:        mlxrt.SidecarVersion,
		Name:           mlxrt.ImportName(modelDir),
		Source:         modelDir,
		Files:          files,
		ManifestDigest: "sha256:fake",
		Renderer:       "qwen3-vl-instruct",
		Parser:         "qwen3",
		Architecture:   "Qwen3ForCausalLM",
		ContextLength:  32768,
		ToolSupport:    true,
		WorkerSums:     sums,
	}
	if err := mlxrt.WriteSidecar(storeDir, side); err != nil {
		t.Fatalf("WriteSidecar: %v", err)
	}

	extra := fmt.Sprintf(
		"  local-mlx:\n    type: embedded\n    engine: mlx\n    model_path: %q\n    context_size: 8192\n    mlx:\n      runtime_dir: %q\n      store_dir: %q\n",
		modelDir, rtDir, storeDir,
	)
	cfgPath := writeDoctorConfig(t, extra)
	out := runDoctor(t, cfgPath)

	// Doctor must never run the llama.cpp runtime resolver on an MLX provider.
	if strings.Contains(out, "local-mlx runtime ") {
		t.Fatalf("doctor reported llama.cpp runtime line for MLX provider:\n%s", out)
	}
	if !mlxrt.Supported() {
		if !strings.Contains(out, "local-mlx engine: mlx") || !strings.Contains(out, "Apple Silicon") {
			t.Fatalf("doctor output on unsupported platform:\n%s", out)
		}
		return
	}
	for _, want := range []string{
		"✓ local-mlx engine: mlx (managed worker, experimental)",
		"✓ local-mlx MLX worker: local user-built runtime (local checksums verified; publisher provenance not independently established)",
		"✓ local-mlx MLX import: Qwen3-4B-MLX (Qwen3ForCausalLM, qwen3-vl-instruct / qwen3, native tools verified)",
		"✓ local-mlx is reachable",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output missing %q:\n%s", want, out)
		}
	}

	// Mutating the source directory makes doctor warn about a stale import.
	if err := os.WriteFile(filepath.Join(modelDir, "extra.bin"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleOut := runDoctor(t, cfgPath)
	if !strings.Contains(staleOut, "✗ local-mlx MLX import:") || !strings.Contains(staleOut, "llmtui mlx import") {
		t.Errorf("doctor output missing stale-import warning:\n%s", staleOut)
	}
}
