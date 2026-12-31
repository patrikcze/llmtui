package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// maxFollowedLinkEntries bounds the workspace scan checkFollowedLinks makes
// before a link-following traversal may run.
const maxFollowedLinkEntries = 200_000

// followOptions describes how one traversal program is told to follow links.
type followOptions struct {
	// letters are the short options that follow links; values are the short
	// options whose attached remainder is data, ending a cluster.
	letters, values string
	// long are full option names. Unambiguous prefixes count too, because
	// getopt accepts them.
	long []string
	// recursive, when set, are the short options that make the program
	// traverse at all; without one of them (or a long form) it follows
	// nothing beyond its own operands.
	recursive     string
	recursiveLong []string
}

var linkFollowers = map[string]followOptions{
	"grep":  {letters: "RS", values: "ABCDdefm", long: []string{"--dereference-recursive"}, recursive: "rR", recursiveLong: []string{"--recursive", "--dereference-recursive"}},
	"egrep": {letters: "RS", values: "ABCDdefm", long: []string{"--dereference-recursive"}, recursive: "rR", recursiveLong: []string{"--recursive", "--dereference-recursive"}},
	"fgrep": {letters: "RS", values: "ABCDdefm", long: []string{"--dereference-recursive"}, recursive: "rR", recursiveLong: []string{"--recursive", "--dereference-recursive"}},
	"rg":    {letters: "L", values: "ABCEMTdefgjmrt", long: []string{"--follow"}},
	"find":  {letters: "L", long: []string{"-follow"}},
	"tree":  {letters: "l", values: "LPIHTo"},
	"du":    {letters: "L", values: "dBIt", long: []string{"--dereference"}},
	"ls":    {letters: "L", values: "ITw", long: []string{"--dereference"}, recursive: "R", recursiveLong: []string{"--recursive"}},
}

func (o followOptions) matches(args []string) bool {
	follows, recurses := false, o.recursive == ""
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "--") {
			name, _, _ := strings.Cut(arg, "=")
			follows = follows || matchesLongPrefix(name, o.long)
			recurses = recurses || matchesLongPrefix(name, o.recursiveLong)
			continue
		}
		if len(arg) < 2 || arg[0] != '-' {
			continue
		}
		for _, long := range o.long {
			follows = follows || arg == long
		}
		for i := 1; i < len(arg); i++ {
			if strings.IndexByte(o.letters, arg[i]) >= 0 {
				follows = true
			}
			if strings.IndexByte(o.recursive, arg[i]) >= 0 {
				recurses = true
			}
			if strings.IndexByte(o.values, arg[i]) >= 0 {
				break
			}
		}
	}
	return follows && recurses
}

func matchesLongPrefix(name string, options []string) bool {
	for _, option := range options {
		if len(name) > 3 && strings.HasPrefix(option, name) {
			return true
		}
	}
	return false
}

// checkFollowedLinks refuses a traversal that follows symbolic links when a
// link it could reach leaves the workspace. Arguments alone cannot show this,
// and an approval does not waive workspace confinement. It recognizes the
// common traversal programs anywhere in the line, including after a pipe; a
// program an approved command starts by other means is outside what this
// process can check without tools.isolation.
func checkFollowedLinks(ctx context.Context, cmdline, root string) error {
	segments := strings.FieldsFunc(cmdline, func(r rune) bool { return strings.ContainsRune("|;&()`", r) })
	for _, segment := range segments {
		fields := strings.Fields(segment)
		for i := range fields {
			fields[i] = strings.Trim(fields[i], "\"'")
		}
		for i, field := range fields {
			options, ok := linkFollowers[filepath.Base(field)]
			if !ok || !options.matches(fields[i+1:]) {
				continue
			}
			if err := rejectEscapingLinks(ctx, root, traversalRoots(fields[i+1:], root)); err != nil {
				return err
			}
			break
		}
	}
	return nil
}

// traversalRoots returns the directories a traversal starts from: every
// operand that is a directory, or the workspace itself.
func traversalRoots(args []string, root string) []string {
	var roots []string
	for _, arg := range args {
		if arg == "" || strings.HasPrefix(arg, "-") {
			continue
		}
		path := filepath.Join(root, arg)
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			roots = append(roots, path)
		}
	}
	if len(roots) == 0 {
		roots = append(roots, root)
	}
	return roots
}

func rejectEscapingLinks(ctx context.Context, root string, pending []string) error {
	rootResolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("the workspace could not be checked for links leaving it: %w", err)
	}
	visited := make(map[string]bool)
	entries := 0
	for len(pending) > 0 {
		dir, err := filepath.EvalSymlinks(pending[0])
		pending = pending[1:]
		if err != nil || visited[dir] {
			continue
		}
		visited[dir] = true
		err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if walkErr != nil {
				return nil // unreadable here is unreadable to the command too
			}
			if entries++; entries > maxFollowedLinkEntries {
				return errors.New("the workspace is too large to check for links leaving it; search without following links")
			}
			if entry.Type()&fs.ModeSymlink == 0 {
				return nil
			}
			target, err := filepath.EvalSymlinks(path)
			if err != nil {
				return nil // dangling: nothing to follow
			}
			if target != rootResolved && !strings.HasPrefix(target, rootResolved+string(filepath.Separator)) {
				name := path
				if rel, err := filepath.Rel(rootResolved, path); err == nil {
					name = filepath.ToSlash(rel)
				}
				return fmt.Errorf("the command follows links and %q leads outside the workspace", name)
			}
			if info, err := os.Stat(target); err == nil && info.IsDir() {
				pending = append(pending, target)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
