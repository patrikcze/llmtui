package tools

import (
	"os"
	"path/filepath"
)

// ResolveTarget reports, for an approval prompt, where a workspace path
// actually leads. resolved is the real workspace-relative path when a link is
// involved and empty otherwise. The error is the refusal the tools would give.
func (r *Runner) ResolveTarget(rel string) (resolved string, exists bool, err error) {
	abs, err := r.resolve(rel)
	if err != nil {
		return "", false, err
	}
	root, err := filepath.EvalSymlinks(r.root)
	if err != nil {
		return "", false, nil
	}
	plain, err := filepath.Rel(r.root, abs)
	if err != nil {
		return "", false, nil
	}
	_, statErr := os.Lstat(abs)
	exists = statErr == nil
	// The deepest existing ancestor decides where a new file would go.
	missing := ""
	for dir := abs; ; dir = filepath.Dir(dir) {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			target, relErr := filepath.Rel(root, filepath.Join(real, missing))
			if relErr == nil && target != plain {
				resolved = target
			}
			return resolved, exists, nil
		}
		if dir == filepath.Dir(dir) {
			return "", exists, nil
		}
		missing = filepath.Join(filepath.Base(dir), missing)
	}
}
