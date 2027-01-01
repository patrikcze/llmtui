package selfupdate

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// SignatureAsset holds the signature of ChecksumsAsset: one base64 Ed25519
// signature a line. More than one line lets a release be signed with an old
// and a new key while installations move to the new one.
const SignatureAsset = ChecksumsAsset + ".sig"

// releaseKeys are the public keys, in base64, whose signature on a release
// this build accepts. The private half exists only as the release workflow's
// secret and the owner's backup. Changing this list changes who can update
// every installation; see docs/self-management.md.
var releaseKeys = []string{"fZbqDk7lCD8lrz4XiB3/cQP3OF/XE2kU57VmVfMa4Ds="}

// maxSignatureBytes bounds a signature file, which is a line or two.
const maxSignatureBytes = 4 << 10

// ErrBadSignature means no accepted key signed the checksums as they are.
var ErrBadSignature = errors.New("the release checksums are not signed by a known release key")

// VerifyChecksums checks that signature holds a signature of checksums, byte
// for byte, by one of this build's release keys. The checksums name each
// archive with its version, so files of an older release cannot pass for a
// newer one.
func VerifyChecksums(checksums, signature []byte) error {
	if len(releaseKeys) == 0 {
		return errors.New("this build has no release key, so it cannot verify an update")
	}
	for _, encoded := range releaseKeys {
		key, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(key) != ed25519.PublicKeySize {
			return errors.New("this build has a malformed release key")
		}
		for line := range strings.Lines(string(signature)) {
			sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(line))
			if err == nil && len(sig) == ed25519.SignatureSize && ed25519.Verify(key, checksums, sig) {
				return nil
			}
		}
	}
	return ErrBadSignature
}

// NewReleaseKey returns a new key pair, both halves in base64.
func NewReleaseKey() (private, public string, err error) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return "", "", fmt.Errorf("generate release key: %w", err)
	}
	return base64.StdEncoding.EncodeToString(priv.Seed()), base64.StdEncoding.EncodeToString(pub), nil
}

// SignChecksums returns the content of SignatureAsset for checksums. It fails
// when this build would not accept the result, so a release signed with a
// wrong key is never published. Errors do not contain the key.
func SignChecksums(checksums []byte, private string) ([]byte, error) {
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(private))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("the private release key is missing or malformed")
	}
	sig := ed25519.Sign(ed25519.NewKeyFromSeed(seed), checksums)
	out := []byte(base64.StdEncoding.EncodeToString(sig) + "\n")
	if err := VerifyChecksums(checksums, out); err != nil {
		return nil, fmt.Errorf("check the new signature: %w", err)
	}
	return out, nil
}

// readSignedChecksums parses the checksums at path after verifying them
// against the signature at sigPath. Both readings use the same bytes.
func readSignedChecksums(path, sigPath string) (Checksums, error) {
	checksums, err := readBounded(path, maxChecksumsBytes)
	if err != nil {
		return nil, err
	}
	signature, err := readBounded(sigPath, maxSignatureBytes)
	if err != nil {
		return nil, err
	}
	if err := VerifyChecksums(checksums, signature); err != nil {
		return nil, err
	}
	return ParseChecksums(bytes.NewReader(checksums))
}

func readBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read download: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("release file exceeds %d bytes", limit)
	}
	return data, nil
}
