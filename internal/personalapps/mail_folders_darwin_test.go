//go:build darwin

package personalapps

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestMailFolderPathsAreUnique runs the bridge's own path functions against
// made-up folders. The script never names an application, so Mail is not
// started or asked for anything.
func TestMailFolderPathsAreUnique(t *testing.T) {
	source, err := os.ReadFile("scripts/mail_bridge.js")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok1 := strings.Cut(string(source), "\nfunction pathSegments(")
	functions, _, ok2 := strings.Cut(rest, "\nfunction findAccount(")
	if !ok1 || !ok2 {
		t.Fatal("the path functions moved")
	}
	script := "function pathSegments(" + functions + `
function folder(name, id, children) {
  return { id: id, name: function () { return name; }, mailboxes: function () { return children || []; } };
}
// Each path must lead to its own folder whatever the order, and a name that
// two siblings share to none of them.
function check(label, folders, want) {
  var paths = pathSegments(folders.map(function (f) { return f.name(); }));
  var found = paths.map(function (p) {
    var hit = navigateToMailbox({ mailboxes: function () { return folders.slice().reverse(); } }, [p]);
    return hit && hit.id;
  });
  var ids = folders.map(function (f, i) { return paths[i] ? f.id : null; });
  if (paths.join('|') !== want || found.join() !== ids.join()) {
    failures.push(label + ': ' + paths.join('|') + ' leads to ' + found.join());
  }
}
var failures = [];
check('plain', [folder('Inbox', 1), folder('Work', 2)], 'Inbox|Work');
check('literal last', [folder('Work', 1), folder('Work', 2), folder('Work (2)', 3)], '||Work (2)');
check('literal first', [folder('Work (2)', 3), folder('Work', 1), folder('Work', 2)], 'Work (2)||');
check('object names', [folder('constructor', 1), folder('__proto__', 2), folder('__proto__', 3)], 'constructor||');
check('no name', [folder('', 1), folder('Work', 2)], '|Work');
var nested = { mailboxes: function () { return [folder('Top', 0, [folder('Work', 1), folder('Work', 2), folder('Work (2)', 3)])]; } };
if (navigateToMailbox(nested, ['Top', 'Work (2)']).id !== 3) failures.push('nested literal');
['Work', 'Work (1)', ''].forEach(function (name) {
  if (navigateToMailbox(nested, ['Top', name]) !== null) failures.push('ambiguous "' + name + '" was resolved');
});
failures.join('; ');`
	out, err := exec.CommandContext(t.Context(), "/usr/bin/osascript", "-l", "JavaScript", "-e", script).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("%s (%v)", out, err)
	}
}
