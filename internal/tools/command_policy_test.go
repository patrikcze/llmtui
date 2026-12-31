package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func requireVerdict(t *testing.T, p GuardrailPolicy, root string, want CommandVerdict, commands ...string) {
	t.Helper()
	for _, cmd := range commands {
		if got := p.ClassifyCommand(cmd, root); got.Verdict != want {
			t.Errorf("ClassifyCommand(%q) = %v (%s), want %v", cmd, got.Verdict, got.Reason, want)
		}
	}
}

func writeTestFile(t *testing.T, root, name, body string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
}

func testRepository(t *testing.T) string {
	t.Helper()
	requireGit(t)
	root := t.TempDir()
	mustGit(t, root, "init", "-q")
	mustGit(t, root, "config", "user.email", "test@example.com")
	mustGit(t, root, "config", "user.name", "Test")
	mustGit(t, root, "config", "commit.gpgsign", "false")
	writeTestFile(t, root, "a.txt", "hello\n")
	mustGit(t, root, "add", "a.txt")
	mustGit(t, root, "commit", "-q", "-m", "init")
	return root
}

func TestGoListPolicy(t *testing.T) {
	t.Setenv("GOFLAGS", "-tags=x")
	p := DefaultGuardrails()
	requireVerdict(t, p, ".", VerdictAuto,
		"go list ./...", "go list -m all", "go list -json ./...", "go list -json=Name,Dir .",
		"go list -deps -test -e ./...", "go list -mod=readonly ./...", "go list -mod vendor ./...",
		"go list -tags integration ./...", "go list -find .",
	)
	requireVerdict(t, p, ".", VerdictAsk,
		"go list -export .", "go list -toolexec=helper .", "go list -toolexec helper .",
		"go list -compiled .", "go list -overlay x.json .", "go list -modfile=other.mod .",
		"go list -C sub .", "go list -u -m all", "go list -m -versions example.com/x",
		"go list -m example.com/x@latest", "go list -mod=mod .", "go list --mod=mod .",
		"go list -mod", "go list -tags", "go list -m=true=x -unknown", "go list -vettool=x .",
		"go list -gcflags=all=-N .", "go version -unknown", "go list -deps=",
	)
}

func TestGoListHonorsEffectiveGoFlags(t *testing.T) {
	p := DefaultGuardrails()
	for _, flags := range []string{"-mod=mod", "-toolexec=helper", "--modfile=x.mod", "-tags=x -overlay=y"} {
		t.Setenv("GOFLAGS", flags)
		requireVerdict(t, p, ".", VerdictAsk, "go list ./...")
	}
	// The go command also reads GOFLAGS from its persistent config file.
	env := filepath.Join(t.TempDir(), "goenv")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOENV", env)
	requireVerdict(t, p, ".", VerdictAuto, "go list ./...")
	if err := os.WriteFile(env, []byte("GOPROXY=off\nGOFLAGS=-mod=mod\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	requireVerdict(t, p, ".", VerdictAsk, "go list ./...")
}

func TestGoListDoesNotConsultVersionControl(t *testing.T) {
	plan := DefaultGuardrails().planCommand("go list ./...", ".")
	if want := []string{"go", "list", "-buildvcs=false", "./..."}; !slices.Equal(plan.argv, want) {
		t.Fatalf("argv = %q, want %q", plan.argv, want)
	}
}

func TestGitPolicyAppliesToEverySubcommand(t *testing.T) {
	root := t.TempDir()
	p := DefaultGuardrails()
	for _, sub := range []string{"status", "log", "diff", "show", "blame", "branch", "remote"} {
		requireVerdict(t, p, root, VerdictAsk,
			"git "+sub+" --output=result.txt", "git "+sub+" --output result.txt", "git "+sub+" --outpu=result.txt",
			"git "+sub+" -o result.txt", "git "+sub+" -oresult.txt", "git "+sub+" --unknown-option",
			"git "+sub+" --ext-diff", "git "+sub+" --textconv", "git "+sub+" --show-signature",
		)
	}
	requireVerdict(t, p, root, VerdictAsk,
		"git log -O order.txt", "git log -n", "git log --pretty=custom",
		"git blame --contents other.txt a.txt", "git blame --ignore-revs-file x a.txt",
		"git branch topic", "git branch --list topic", "git remote show origin", "git remote update",
		"git status -v", "git diff --no-index a.txt b.txt", "git diff --submodule=diff",
		"git status --ignore-submodules=none",
		"git log -p", "git log -U3 main.go", "git log --cc", "git show HEAD HEAD:main.go",
	)
	// Without a repository git compares any two files or directories.
	requireVerdict(t, p, root, VerdictAsk, "git diff a.txt b.txt")
	writeTestFile(t, root, ".git/config", "")
	requireVerdict(t, p, root, VerdictAuto,
		"git status", "git status --porcelain", "git status -sb", "git status -uno",
		"git log -5 --oneline --graph", "git log -n 5 --stat", "git log --since yesterday --author me",
		"git log --pretty=oneline", "git log -L1,5:main.go",
		"git diff --cached --name-only", "git diff HEAD -- main.go", "git show --stat HEAD",
		"git show HEAD:main.go", "git blame -L 1,5 main.go", "git blame -w main.go",
		"git branch", "git branch -a", "git branch -vv", "git remote -v",
	)
	// After "--" a token is a path, whatever it looks like.
	requireVerdict(t, p, root, VerdictAuto, "git log -- --output", "git diff -- --ext-diff")
}

// A pathspec that merely looks like a hardening flag must not switch the
// hardening off.
func TestGitHardeningIgnoresPathspecs(t *testing.T) {
	plan := DefaultGuardrails().planCommand("git diff -- --no-ext-diff", t.TempDir())
	separator := slices.Index(plan.argv, "--")
	if i := slices.Index(plan.argv, "--no-ext-diff"); i < 0 || i > separator || plan.argv[separator+1] != "--no-ext-diff" {
		t.Fatalf("argv = %q, want --no-ext-diff before the separator", plan.argv)
	}
}

func TestGitLogOutputOptionNeverRunsAutomatically(t *testing.T) {
	root := testRepository(t)
	r := NewRunner(root, 64)
	if !r.NeedsApproval(Call{Tool: ToolRunCommand, Body: "git log -1 --output=a.txt"}) {
		t.Fatal("git log --output was auto-approved")
	}
	if data, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(data) != "hello\n" {
		t.Fatalf("a.txt = %q, %v", data, err)
	}
	res := r.Execute(Call{Tool: ToolRunCommand, Body: "git log -1 --oneline"})
	if res.Err != nil || !strings.Contains(res.Output, "init") {
		t.Fatalf("git log control = %q, %v", res.Output, res.Err)
	}
}

func TestGitAsksWhenRepositoryConfigCanRunPrograms(t *testing.T) {
	for name, config := range map[string]string{
		"filter":         "[filter \"x\"]\n\tclean = helper\n",
		"mixed case":     "[FILTER \"x\"]\n\tprocess = helper\n",
		"include":        "[include]\n\tpath = other.cfg\n",
		"includeIf":      "[includeIf \"gitdir:/\"]\n\tpath = other.cfg\n",
		"other worktree": "[core]\n\tworktree = /\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := testRepository(t)
			p := DefaultGuardrails()
			reads := []string{"git status", "git diff", "git blame a.txt"}
			requireVerdict(t, p, root, VerdictAuto, reads...)
			file, err := os.OpenFile(filepath.Join(root, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.WriteString(config); err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
			requireVerdict(t, p, root, VerdictAsk, reads...)
			// git discovers the repository from any subdirectory.
			sub := filepath.Join(root, "sub")
			if err := os.Mkdir(sub, 0o755); err != nil {
				t.Fatal(err)
			}
			requireVerdict(t, p, sub, VerdictAsk, "git status")
			// Object reads never convert working-tree content.
			requireVerdict(t, p, root, VerdictAuto, "git log --oneline", "git show HEAD")
		})
	}
}

func TestGitWorktreeConfigIsChecked(t *testing.T) {
	root := testRepository(t)
	linked := filepath.Join(t.TempDir(), "linked")
	mustGit(t, root, "worktree", "add", "-q", linked)
	p := DefaultGuardrails()
	requireVerdict(t, p, linked, VerdictAuto, "git status")
	mustGit(t, root, "config", "filter.x.clean", "cat")
	requireVerdict(t, p, linked, VerdictAsk, "git status")
}

// log.showSignature plus gpg.program launches a program for a signed commit.
// The commit below carries an inert, invalid signature.
func TestGitLogDoesNotRunConfiguredSignatureProgram(t *testing.T) {
	root := testRepository(t)
	marker := filepath.Join(t.TempDir(), "ran")
	helper := filepath.Join(root, "verify.sh")
	gitMarkerHelper(t, helper, marker)
	head := strings.TrimSpace(gitOutput(t, root, "", "cat-file", "commit", "HEAD"))
	headers, message, _ := strings.Cut(head, "\n\n")
	signed := headers + "\ngpgsig -----BEGIN PGP SIGNATURE-----\n \n AAAA\n -----END PGP SIGNATURE-----\n\n" + message + "\n"
	id := strings.TrimSpace(gitOutput(t, root, signed, "hash-object", "-t", "commit", "-w", "--stdin"))
	mustGit(t, root, "update-ref", "HEAD", id)
	mustGit(t, root, "config", "log.showSignature", "true")
	mustGit(t, root, "config", "gpg.program", helper)
	mustGit(t, root, "config", "format.pretty", "%G?")

	r := NewRunner(root, 64)
	for _, cmd := range []string{"git log -1", "git show HEAD"} {
		call := Call{Tool: ToolRunCommand, Body: cmd}
		if r.NeedsApproval(call) {
			t.Fatalf("%s should stay automatic", cmd)
		}
		if res := r.Execute(call); res.Err != nil || !strings.Contains(res.Output, "init") {
			t.Fatalf("%s = %q, %v", cmd, res.Output, res.Err)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the configured signature program ran without approval")
	}
}

func TestLocalContextDoesNotRunConfiguredCleanFilter(t *testing.T) {
	root := testRepository(t)
	marker := filepath.Join(t.TempDir(), "ran")
	helper := filepath.Join(root, "clean.sh")
	gitMarkerHelper(t, helper, marker)
	writeTestFile(t, root, ".gitattributes", "*.txt filter=x\n")
	mustGit(t, root, "config", "filter.x.clean", helper)
	writeTestFile(t, root, "a.txt", "other\n")
	result := (&defaultLocalContextCollector{root: root}).workspace(t.Context())
	if !result.GitUnavailable {
		t.Errorf("workspace = %+v, want git status unavailable", result)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the configured clean filter ran without approval")
	}
}

// Every automatic program has a reviewed spec, so options that write files or
// launch helpers must be absent from it.
func TestAutomaticCommandsWithWritingOptionsAsk(t *testing.T) {
	p := DefaultGuardrails()
	requireVerdict(t, p, t.TempDir(), VerdictAsk,
		"file -C -m magic", "file --compile", "file -z archive.gz", "file -p main.go", "file -f names.txt",
		"tree -R -L 1", "tree -o out.txt", "tree --output=out.txt", "tree -H base", "tree --fromfile list.txt",
		"date 010203042026", "date -s 2026-01-01", "date --set=2026-01-01",
		"find . -fprint out.txt", "find . -fprintf out.txt x", "find . -delete", "find . -exec cat",
		"cat -l main.go", "wc --files0-from=list.txt", "du --files0-from=list.txt", "ls --unknown",
		"rg --pre=helper x main.go", "rg --pre-glob x y main.go", "rg -z x main.go", "tail -f server.log",
		"find -- . -delete", "find -- . -name x", "find . -name -delete",
		"tree -Lo 2 out.txt", "tree -L2", "tree -aL 2", "tree -Po x out.txt",
		"grep --context -r x", "grep -C -r x", "head -n -5 main.go",
		"pwd --unknown", "which --unknown x", "stat -f x", "head -n",
	)
	requireVerdict(t, p, t.TempDir(), VerdictAuto,
		"file -b main.go", "tree -L 2 -d", "date", "date -u", "date -Iseconds",
		"find . -maxdepth 2 -name main.go -type f", "wc -lw main.go", "du -sh .", "du -d 1", "stat main.go",
		"grep --context=3 x main.go", "ls -la", "which go", "pwd", "head -n 5 main.go", "head -n5 main.go", "tail -20 server.log",
	)
}

// New automatic programs need a deliberate review: this list is the review
// record, and has to change together with the table.
func TestAutomaticCommandSetIsReviewed(t *testing.T) {
	want := []string{"cat", "date", "dir", "du", "file", "find", "grep", "head", "ls", "pwd", "rg", "stat", "tail", "tree", "wc", "which"}
	var got []string
	for name := range readOnlyCommands {
		got = append(got, name)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("automatic programs = %q, want %q", got, want)
	}
}

func TestRecursiveContentSearchAsks(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "main.go", "package main\n")
	writeTestFile(t, root, "src/x.go", "package src\n")
	recursive := []string{
		"grep -r TODO .", "grep -rn TODO src", "grep --recursive TODO .", "rg TODO", "rg TODO src",
		"rg -e TODO", "rg -n TODO main.go src", "rg TODO missing.txt",
	}
	p := DefaultGuardrails()
	requireVerdict(t, p, root, VerdictAsk, recursive...)
	requireVerdict(t, p, root, VerdictAuto, "grep -n TODO main.go", "rg TODO main.go", "rg -e TODO main.go", "rg --files", "find . -name x.go")
	p.RequireApprovalForSecretReads = false
	requireVerdict(t, p, root, VerdictAuto, recursive...)
	requireVerdict(t, p, root, VerdictAsk, "grep -R TODO .")
}

func TestSecretPolicyCoversRevisionsAndAliases(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, ".env", "PLACEHOLDER=1\n")
	writeTestFile(t, root, "main.go", "package main\n")
	p := DefaultGuardrails()
	requireVerdict(t, p, root, VerdictAsk,
		"git show HEAD:.env", "git show main:config/server.key", "git show :/.env", "git show :0:.env",
		"git log -L1,5:.env", "git diff HEAD:.env HEAD~1:.env", "git show HEAD:../id_rsa",
	)
	requireVerdict(t, p, root, VerdictAuto, "git show HEAD:main.go", "git show HEAD:docs/tokenizer.go")

	symlinkOrSkip(t, ".env", filepath.Join(root, "notes.txt"))
	symlinkOrSkip(t, "main.go", filepath.Join(root, "alias.go"))
	requireVerdict(t, p, root, VerdictAsk, "cat notes.txt", "grep x notes.txt", "head -5 notes.txt")
	requireVerdict(t, p, root, VerdictAuto, "cat alias.go")

	r := NewRunner(root, 64)
	for _, call := range []Call{
		{Tool: ToolReadFile, Path: "notes.txt"},
		{Tool: ToolGrep, Path: "notes.txt", Body: "x"},
		{Tool: ToolReadMultipleFiles, Paths: [MaxReadMultipleFiles]string{"main.go", "notes.txt"}, PathCount: 2},
		{Tool: ToolEditFile, Path: "notes.txt", OldText: "a", NewText: "b", DryRun: true},
	} {
		if !r.NeedsApproval(call) {
			t.Errorf("%s through an alias of a secret file was auto-approved", call.Tool)
		}
	}
	if r.NeedsApproval(Call{Tool: ToolReadFile, Path: "alias.go"}) {
		t.Error("an alias of an ordinary file should stay automatic")
	}
	// An approved read still leaves nothing for later context to reuse.
	res := r.Execute(Call{Tool: ToolReadFile, Path: "notes.txt"})
	if res.Err != nil || len(res.Captures) != 0 || len(res.Entities) != 0 {
		t.Errorf("approved secret alias read kept %d captures, %d entities, err %v", len(res.Captures), len(res.Entities), res.Err)
	}
}

func TestReviewedCommandRunsWithoutShell(t *testing.T) {
	for cmd, direct := range map[string]bool{
		"cat main.go": true, "git status": true, "go version": true,
		"cat main.go | wc -l": false, "cat 'main.go'": false, "make build": false, "git push": false,
	} {
		if got := DefaultGuardrails().planCommand(cmd, ".").runsDirectly(); got != direct {
			t.Errorf("planCommand(%q).runsDirectly() = %v, want %v", cmd, got, direct)
		}
	}
}

// git accepts a directory above or beside the obvious one when the nearest
// .git is not a real repository, so its configuration has to count too.
func TestGitConfigIsCheckedForEveryDiscoverableRepository(t *testing.T) {
	filter := "[filter \"x\"]\n\tclean = helper\n"
	for name, build := range map[string]func(root string){
		"empty .git below a parent repository": func(root string) {
			writeTestFile(t, root, ".git/placeholder", "")
			writeTestFile(t, filepath.Dir(root), ".git/config", filter)
		},
		"bare layout beside a .git file": func(root string) {
			writeTestFile(t, root, ".git", "not a pointer\n")
			writeTestFile(t, root, "HEAD", "ref: refs/heads/main\n")
			writeTestFile(t, root, "config", filter)
		},
		"bare layout with a common directory": func(root string) {
			writeTestFile(t, root, "HEAD", "ref: refs/heads/main\n")
			writeTestFile(t, root, "commondir", "shared\n")
			writeTestFile(t, root, "shared/config", filter)
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "work")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			build(root)
			requireVerdict(t, DefaultGuardrails(), root, VerdictAsk, "git status")
		})
	}
}

func TestGitPatchesLeaveOutSecretFiles(t *testing.T) {
	root := testRepository(t)
	for _, name := range []string{".env", "sub/API-Token.txt", ".ssh/config"} {
		writeTestFile(t, root, name, "PLACEHOLDER old\n")
	}
	writeTestFile(t, root, "sub/b.txt", "visible old\n")
	mustGit(t, root, "add", "-A")
	mustGit(t, root, "commit", "-q", "-m", "second")
	for _, name := range []string{".env", "sub/API-Token.txt", ".ssh/config"} {
		writeTestFile(t, root, name, "PLACEHOLDER new\n")
	}
	writeTestFile(t, root, "sub/b.txt", "visible new\n")

	r := NewRunner(root, 64)
	for _, cmd := range []string{
		"git diff", "git diff HEAD", "git diff HEAD sub", "git diff HEAD -- sub", "git diff -U1 HEAD~1", "git show", "git show HEAD",
	} {
		call := Call{Tool: ToolRunCommand, Body: cmd}
		if r.NeedsApproval(call) {
			t.Errorf("%s should stay automatic", cmd)
		}
		res := r.Execute(call)
		if res.Err != nil || !strings.Contains(res.Output, "visible") {
			t.Errorf("%s = %q, %v, want the ordinary change", cmd, res.Output, res.Err)
		}
		if strings.Contains(res.Output, "PLACEHOLDER") {
			t.Errorf("%s printed the content of a secret file", cmd)
		}
	}
	// Names stay visible: only the content is withheld.
	res := r.Execute(Call{Tool: ToolRunCommand, Body: "git diff --name-only"})
	if res.Err != nil || !strings.Contains(res.Output, ".env") {
		t.Errorf("git diff --name-only = %q, %v", res.Output, res.Err)
	}
	// A path given before an option must not lift the limit.
	if res := r.Execute(Call{Tool: ToolRunCommand, Body: "git diff sub -U1"}); strings.Contains(res.Output, "PLACEHOLDER") {
		t.Error("git diff with a trailing option printed the content of a secret file")
	}
}

func TestSecretPathspecsMatchTheSecretPathRule(t *testing.T) {
	root := testRepository(t)
	for _, name := range []string{
		".env", "a/.ENV.local", "server.PEM", "x/y.key", "id_rsa", "id_rsa.pub", "id_rsa2", ".npmrc", "b/.ssh/known", ".gnupg/x",
		"db-password.yaml", "api_secret.json", "tokens.txt", "my token", "api-key.txt", "apikey", "tokenizer.go", "secretary.md",
		"env", "main.go", "docs/environment.md", "keys/readme.md", "passwords", "credentials", "credential_helper.go",
	} {
		writeTestFile(t, root, name, "x\n")
	}
	mustGit(t, root, "add", "-A")
	shown := strings.Split(strings.TrimSpace(gitOutput(t, root, "", append([]string{"ls-files", "-z", "--"}, secretPathspecs...)...)), "\x00")
	for _, name := range strings.Split(gitOutput(t, root, "", "ls-files", "-z"), "\x00") {
		if name == "" {
			continue
		}
		if got, want := !slices.Contains(shown, name), IsSecretPath(name); got != want {
			t.Errorf("%q excluded = %v, IsSecretPath = %v", name, got, want)
		}
	}
}

func TestShellLineQuotesEveryArgument(t *testing.T) {
	requireGit(t)
	plan := commandPlan{argv: []string{"printf", "%s,", "a b", "it's", "$HOME", ":(x)*"}}
	out, err := exec.Command("sh", "-c", plan.shellLine()).Output()
	if err != nil || string(out) != "a b,it's,$HOME,:(x)*," {
		t.Fatalf("output = %q, %v", out, err)
	}
}
