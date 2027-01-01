package selfupdate

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"
)

// testReleaseKey is a fixed key that no build accepts.
func testReleaseKey(n byte) ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(bytes.Repeat([]byte{n}, ed25519.SeedSize))
}

// useTestReleaseKey makes test key n the only accepted one during the test.
func useTestReleaseKey(t *testing.T, n byte) ed25519.PrivateKey {
	t.Helper()
	key := testReleaseKey(n)
	acceptReleaseKeys(t, publicOf(key))
	return key
}

func acceptReleaseKeys(t *testing.T, keys ...string) {
	t.Helper()
	old := releaseKeys
	releaseKeys = keys
	t.Cleanup(func() { releaseKeys = old })
}

func publicOf(key ed25519.PrivateKey) string {
	return base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))
}

func signWith(key ed25519.PrivateKey, data []byte) []byte {
	return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, data)) + "\n")
}

func TestVerifyChecksums(t *testing.T) {
	data := []byte("abc  ./llmtui-v1.0.0-linux-amd64.tar.gz\n")
	one, two := testReleaseKey(1), testReleaseKey(2)
	good := signWith(one, data)
	tests := []struct {
		name string
		keys []string
		data []byte
		sig  []byte
		ok   bool
	}{
		{"signed", []string{publicOf(one)}, data, good, true},
		{"second accepted key", []string{publicOf(two), publicOf(one)}, data, good, true},
		{"old and new signature", []string{publicOf(two)}, data, append(bytes.Clone(good), signWith(two, data)...), true},
		{"no final newline", []string{publicOf(one)}, data, bytes.TrimSpace(good), true},
		{"other key", []string{publicOf(two)}, data, good, false},
		{"changed checksums", []string{publicOf(one)}, append(bytes.Clone(data), '\n'), good, false},
		{"empty signature", []string{publicOf(one)}, data, nil, false},
		{"not base64", []string{publicOf(one)}, data, []byte("signed, honest\n"), false},
		{"short signature", []string{publicOf(one)}, data, []byte("AAAA\n"), false},
		{"build without a key", nil, data, good, false},
		{"malformed key", []string{"AAAA"}, data, good, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			acceptReleaseKeys(t, tt.keys...)
			if err := VerifyChecksums(tt.data, tt.sig); (err == nil) != tt.ok {
				t.Errorf("VerifyChecksums = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

// Keys built into the program must be usable, or no installation can update.
func TestBuiltInReleaseKeysAreWellFormed(t *testing.T) {
	if len(releaseKeys) == 0 {
		t.Error("no release key is built in")
	}
	for _, encoded := range releaseKeys {
		if key, err := base64.StdEncoding.DecodeString(encoded); err != nil || len(key) != ed25519.PublicKeySize {
			t.Errorf("malformed release key %q", encoded)
		}
		for n := byte(0); n < 4; n++ {
			if encoded == publicOf(testReleaseKey(n)) {
				t.Error("a test key is built in")
			}
		}
	}
}

func TestSignChecksums(t *testing.T) {
	private, public, err := NewReleaseKey()
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("sums")
	acceptReleaseKeys(t, public)
	sig, err := SignChecksums(data, private+"\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyChecksums(data, sig); err != nil {
		t.Error(err)
	}

	// A key that installations do not know must stop the release.
	acceptReleaseKeys(t, publicOf(testReleaseKey(1)))
	if _, err := SignChecksums(data, private); !errors.Is(err, ErrBadSignature) {
		t.Errorf("signing with an unknown key = %v, want ErrBadSignature", err)
	}
	for _, bad := range []string{"", "AAAA", "not a key"} {
		if _, err := SignChecksums(data, bad); err == nil || (bad != "" && strings.Contains(err.Error(), bad)) {
			t.Errorf("SignChecksums with key %q = %v", bad, err)
		}
	}
}

// Each release is complete and its checksums match the archive; only the
// signature is wrong.
func TestExecuteUpdateRefusesAReleaseItCannotVerify(t *testing.T) {
	tests := map[string]func([]byte) []byte{
		"unsigned":        nil,
		"other key":       func(sums []byte) []byte { return signWith(testReleaseKey(2), sums) },
		"other checksums": func([]byte) []byte { return signWith(testReleaseKey(1), []byte("those of another release\n")) },
		"oversized":       func([]byte) []byte { return bytes.Repeat([]byte("A"), maxSignatureBytes+1) },
	}
	for name, sign := range tests {
		t.Run(name, func(t *testing.T) {
			allowTestDownloadHost(t)
			useTestReleaseKey(t, 1)
			srv, archive := serveRelease(t, "v9.9.9", false, sign)
			target, _ := TargetForScope(ScopeSystem, t.TempDir())
			build := BuildInfo{Version: "v1.0.0", OS: runtime.GOOS, Arch: runtime.GOARCH}
			client := testClient(srv.URL)
			plan, err := PlanUpdate(context.Background(), client, build, target, false)
			if err != nil {
				t.Fatal(err)
			}
			var progress strings.Builder
			if err := ExecuteUpdate(context.Background(), client, plan, io.Writer(&progress)); err == nil {
				t.Error("the release was installed")
			}
			if strings.Contains(progress.String(), archive) {
				t.Error("the archive was downloaded before the signature was checked")
			}
			if _, err := os.Stat(target.BinPath); !os.IsNotExist(err) {
				t.Errorf("binary present after a refused update (err=%v)", err)
			}
		})
	}
}
