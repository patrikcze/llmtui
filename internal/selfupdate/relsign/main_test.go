package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestKeygenKeepsThePrivateKeyPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "release.key")
	var out strings.Builder
	if err := run([]string{"keygen", path}, os.Getenv, &out); err != nil {
		t.Fatal(err)
	}
	private, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), strings.TrimSpace(string(private))) {
		t.Error("the private key was printed")
	}
	public, err := os.ReadFile(path + ".pub")
	if err != nil || !strings.Contains(out.String(), strings.TrimSpace(string(public))) {
		t.Errorf("the public key was not printed (err=%v)", err)
	}
	if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Errorf("key file mode = %v, err=%v, want 0600", info.Mode(), err)
	}
	if err := run([]string{"keygen", path}, os.Getenv, &out); err == nil {
		t.Error("an existing key was replaced")
	}
}

func TestSignLeavesNothingWithoutAnAcceptedKey(t *testing.T) {
	dir := t.TempDir()
	sums, key := filepath.Join(dir, "checksums.txt"), filepath.Join(dir, "release.key")
	if err := os.WriteFile(sums, []byte("sums\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := run([]string{"keygen", key}, os.Getenv, &out); err != nil {
		t.Fatal(err)
	}
	unknown, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"no key": "", "unknown key": string(unknown)} {
		if err := run([]string{"sign", sums}, func(string) string { return value }, &out); err == nil {
			t.Errorf("%s: signing succeeded", name)
		}
		if _, err := os.Stat(sums + ".sig"); !os.IsNotExist(err) {
			t.Errorf("%s: a signature file was written", name)
		}
	}
}
