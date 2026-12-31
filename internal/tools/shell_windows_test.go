package tools

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

const echoArgsEnv = "LLMTUI_TEST_ECHO_ARGS"

func TestMain(m *testing.M) {
	if os.Getenv(echoArgsEnv) != "" {
		if err := json.NewEncoder(os.Stdout).Encode(os.Args[1:]); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// echoArgs is this test binary, copied under name into dir and told by the
// environment to print its arguments as JSON.
func echoArgs(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(echoArgsEnv, "1")
	return path
}

func TestShellLineArrivesAsWritten(t *testing.T) {
	dir := t.TempDir()
	exe := echoArgs(t, dir, "echo args.exe")
	for _, tt := range []struct {
		line string
		want []string
	}{
		{`-m "fix the bug"`, []string{"-m", "fix the bug"}},
		{`"C:\with space\file.txt" plain`, []string{`C:\with space\file.txt`, "plain"}},
		{`"" last`, []string{"", "last"}},
		{`"say \"hi\""`, []string{`say "hi"`}},
		{`"dir with space\\" next`, []string{`dir with space\`, "next"}},
		{`"příliš žluťoučký"`, []string{"příliš žluťoučký"}},
	} {
		cmd := shellCommand(t.Context(), `"`+exe+`" `+tt.line)
		cmd.Dir = dir
		out, err := cmd.Output()
		var got []string
		if err == nil {
			err = json.Unmarshal(out, &got)
		}
		if err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("%s: got %q from %q, err %v", tt.line, got, out, err)
		}
	}
}

func TestDirectArgumentsArriveAsGiven(t *testing.T) {
	exe := echoArgs(t, t.TempDir(), "echo args.exe")
	want := []string{"with space", `say "hi"`, "", `ends with \`, `a b\`, "žluťoučký", "%PATH%", "a&b"}
	out, err := exec.CommandContext(t.Context(), exe, want...).Output()
	var got []string
	if err == nil {
		err = json.Unmarshal(out, &got)
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %q, err %v", got, err)
	}
}
