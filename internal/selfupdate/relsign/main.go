// Command relsign creates llmtui's release key and signs a release's
// checksums with it. It is a maintainer and release-workflow tool, run with
// "go run", and is not part of any release. See docs/self-management.md.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/patrikcze/llmtui/internal/selfupdate"
)

// keyEnv carries the private key, so that it is never on a command line.
const keyEnv = "LLMTUI_RELEASE_KEY"

func main() {
	if err := run(os.Args[1:], os.Getenv, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "relsign:", err)
		os.Exit(1)
	}
}

func run(args []string, getenv func(string) string, out io.Writer) error {
	if len(args) != 2 {
		return errors.New("usage: relsign keygen <new key file> | relsign sign <checksums file>")
	}
	switch args[0] {
	case "keygen":
		return keygen(args[1], out)
	case "sign":
		return sign(args[1], getenv(keyEnv), out)
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

// keygen writes the private key to path and prints only the public one.
func keygen(path string, out io.Writer) error {
	private, public, err := selfupdate.NewReleaseKey()
	if err != nil {
		return err
	}
	if err := create(path, private+"\n", 0o600); err != nil {
		return err
	}
	if err := create(path+".pub", public+"\n", 0o644); err != nil {
		return err
	}
	fmt.Fprintf(out, "Private key: %s (keep it secret and back it up)\nPublic key:  %s\n", path, public)
	return nil
}

// create never replaces a file: overwriting a key would lose it.
func create(path, content string, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return fmt.Errorf("create key file: %w", err)
	}
	_, err = f.WriteString(content)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("write key file: %w", err)
	}
	return nil
}

func sign(path, private string, out io.Writer) error {
	checksums, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read checksums: %w", err)
	}
	signature, err := selfupdate.SignChecksums(checksums, private)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".sig", signature, 0o644); err != nil {
		return fmt.Errorf("write signature: %w", err)
	}
	fmt.Fprintf(out, "Signed %s\n", path)
	return nil
}
