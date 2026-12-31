package cache

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/patrikcze/llmtui/internal/atomicfile"
)

const (
	accountSaltFile = "account-salt"
	accountSaltSize = 32
)

// AccountID returns a stand-in for a credential that is safe to use in a Key:
// equal for equal credentials, and without the random salt kept beside the
// entries it says nothing about the credential. No credential gives "". On an
// error the caller cannot tell accounts apart and must not use the cache.
func (c *Cache) AccountID(credential string) (string, error) {
	if credential == "" {
		return "", nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.accountSalt == nil {
		salt, err := loadAccountSalt(c.dir)
		if err != nil {
			return "", c.remember(err)
		}
		c.accountSalt = salt
	}
	mac := hmac.New(sha256.New, c.accountSalt)
	mac.Write([]byte(credential))
	return hex.EncodeToString(mac.Sum(nil)[:16]), nil
}

func loadAccountSalt(dir string) ([]byte, error) {
	path := filepath.Join(dir, accountSaltFile)
	salt, err := os.ReadFile(path)
	if err == nil && len(salt) == accountSaltSize {
		return salt, nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read cache account salt: %w", err)
	}
	// Missing or damaged. A new salt only makes older entries unreachable.
	salt = make([]byte, accountSaltSize)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("create cache account salt: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create cache directory: %w", err)
	}
	if err := atomicfile.WriteFile(path, salt, 0o600); err != nil {
		return nil, fmt.Errorf("write cache account salt: %w", err)
	}
	return salt, nil
}
