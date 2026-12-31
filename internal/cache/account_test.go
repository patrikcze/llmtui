package cache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAccountIDTellsCredentialsApart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "responses")
	c := New(dir, time.Hour, 1, true)
	id := func(c *Cache, credential string) string {
		t.Helper()
		got, err := c.AccountID(credential)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if id(c, "") != "" {
		t.Error("no credential has an identity")
	}
	a, b := id(c, "synthetic-key-a"), id(c, "synthetic-key-b")
	if a == b || a == "" || strings.Contains(a, "synthetic") {
		t.Fatalf("ids %q and %q", a, b)
	}
	if id(New(dir, time.Hour, 1, true), "synthetic-key-a") != a {
		t.Error("the identity does not survive a restart")
	}
	if id(New(t.TempDir(), time.Hour, 1, true), "synthetic-key-a") == a {
		t.Error("the identity is the same without the salt")
	}

	key := Key{Provider: "p", UserMessage: "hi", Account: a}
	if err := c.Put(key, Entry{Response: "for a"}); err != nil {
		t.Fatal(err)
	}
	for name, account := range map[string]string{"another account": b, "anonymous": ""} {
		if _, hit, _ := c.Get(Key{Provider: "p", UserMessage: "hi", Account: account}); hit {
			t.Errorf("%s got the answer", name)
		}
	}
	if removed, err := c.Clear(); err != nil || removed != 1 {
		t.Errorf("cleared %d, err %v", removed, err)
	}
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if strings.Contains(string(data)+path, "synthetic") {
			t.Errorf("%s holds a credential", path)
		}
		if os.PathSeparator == '/' && info.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v", path, info.Mode())
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAccountIDFailsWithoutASalt(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(filepath.Join(file, "cache"), time.Hour, 1, true)
	if id, err := c.AccountID("synthetic-key"); err == nil || id != "" || strings.Contains(err.Error(), "synthetic") {
		t.Fatalf("id %q, err %v", id, err)
	}
}
