package tools

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// This file is the positive policy behind run_command's automatic verdict.
//
// A command is eligible to run without approval only when its program has a
// reviewed commandSpec and every option in the line is listed there with its
// arity. Anything the table does not know (a new option, an abbreviation, a
// missing value) asks. The parsed argument vector is also what executes, so
// the command that was classified and the command that runs cannot differ.
//
// Adding a program or an option here is a security decision: list only forms
// that cannot write, launch a helper, reach the network, or follow links out
// of the workspace while traversing it.

// optionKind says how an allowlisted option takes its value.
type optionKind uint8

const (
	// optFlag takes no value.
	optFlag optionKind = iota
	// optValue requires a value, attached ("-n5", "--max=5") or as the next
	// argument ("-n 5").
	optValue
	// optAttached takes an optional value that can only be attached.
	optAttached
)

// commandSpec lists the options one program (or git/go subcommand) may use
// and still be considered read-only.
type commandSpec struct {
	// flags are single-letter options without a value; they may be clustered.
	flags string
	// values are single-letter options that require a value.
	values string
	// attached are single-letter options with an optional attached value.
	attached string
	// words are options matched as a whole token, including their dashes.
	words map[string]optionKind
	// noClusters disables getopt-style clusters, for programs whose options
	// are single-dash words (find, go) or not combinable (git).
	noClusters bool
	// ownValues are single-letter options whose value must be a separate
	// argument, for programs that keep reading the token as more options.
	ownValues string
	// noTerminator marks programs that keep interpreting options after "--".
	noTerminator bool
	// numeric permits "-20" style counts.
	numeric bool
	// check inspects the parsed arguments and returns why they need approval,
	// or "".
	check func(p GuardrailPolicy, args parsedArgs, root string) string
	// reason justifies the automatic verdict.
	reason string
}

// parsedArgs is an argument list split according to a commandSpec.
type parsedArgs struct {
	options  map[string]string
	operands []string
}

func (a parsedArgs) has(names ...string) bool {
	for _, name := range names {
		if _, ok := a.options[name]; ok {
			return true
		}
	}
	return false
}

// parse splits args by the spec. The second result explains why the arguments
// are not covered by the policy; it is empty on success.
func (s commandSpec) parse(args []string) (parsedArgs, string) {
	out := parsedArgs{options: make(map[string]string)}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if s.noTerminator {
				return out, "-- does not end the options of this program"
			}
			out.operands = append(out.operands, args[i+1:]...)
			return out, ""
		}
		if len(arg) < 2 || arg[0] != '-' {
			out.operands = append(out.operands, arg)
			continue
		}
		if s.numeric && isDecimal(arg[1:]) {
			out.options["-#"] = arg[1:]
			continue
		}
		name, value, joined := strings.Cut(arg, "=")
		if kind, ok := s.words[name]; ok {
			switch {
			case joined && kind == optFlag:
				return out, "option " + name + " does not take a value"
			case joined || kind != optValue:
				out.options[name] = value
			case i+1 >= len(args):
				return out, "option " + name + " is missing its value"
			case strings.HasPrefix(args[i+1], "-"):
				return out, "option " + name + " is followed by another option"
			default:
				i++
				out.options[name] = args[i]
			}
			continue
		}
		if strings.HasPrefix(arg, "--") {
			return out, "option " + name + " is not on the reviewed read-only list"
		}
		consumed, reason := s.parseShort(arg, args[i+1:], out.options)
		if reason != "" {
			return out, reason
		}
		i += consumed
	}
	return out, ""
}

// parseShort handles one single-dash token and reports how many following
// arguments it consumed.
func (s commandSpec) parseShort(arg string, rest []string, options map[string]string) (int, string) {
	for i := 1; i < len(arg); i++ {
		letter := arg[i : i+1]
		name := "-" + letter
		switch {
		case strings.Contains(s.ownValues, letter) && len(arg) > 2:
			return 0, "option " + name + " must stand alone, with its value as the next argument"
		case strings.Contains(s.values+s.ownValues, letter):
			if i+1 < len(arg) {
				options[name] = arg[i+1:]
				return 0, ""
			}
			if len(rest) == 0 {
				return 0, "option " + name + " is missing its value"
			}
			// Implementations differ on whether some values are optional, so a
			// dash here could be read as data by one and as an option by another.
			if strings.HasPrefix(rest[0], "-") {
				return 0, "option " + name + " is followed by another option"
			}
			options[name] = rest[0]
			return 1, ""
		case strings.Contains(s.attached, letter):
			options[name] = arg[i+1:]
			return 0, ""
		case strings.Contains(s.flags, letter):
			options[name] = ""
			if s.noClusters && len(arg) > 2 {
				return 0, "option " + arg + " is not on the reviewed read-only list"
			}
		default:
			return 0, "option " + name + " is not on the reviewed read-only list"
		}
	}
	return 0, ""
}

func isDecimal(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// optionWords builds a commandSpec.words table.
func optionWords(flags, values, attached string) map[string]optionKind {
	words := make(map[string]optionKind)
	for _, name := range strings.Fields(flags) {
		words[name] = optFlag
	}
	for _, name := range strings.Fields(values) {
		words[name] = optValue
	}
	for _, name := range strings.Fields(attached) {
		words[name] = optAttached
	}
	return words
}

// readOnlyCommands are the inspection programs that may run without per-call
// approval in the forms their spec lists.
var readOnlyCommands = map[string]commandSpec{
	"ls": {
		flags: "1AaBCFGHhiklmnopqRrSstuUcfgdx",
		words: optionWords("--all --almost-all --human-readable --recursive --reverse --size --inode "+
			"--directory --no-group --numeric-uid-gid --file-type --full-time --group-directories-first",
			"--sort --time --time-style", "--color --classify"),
	},
	"cat": {
		flags: "AbeEnstTuv",
		words: optionWords("--number --number-nonblank --show-all --show-ends --show-tabs --show-nonprinting --squeeze-blank", "", ""),
	},
	"head": {
		flags: "qv", values: "nc", numeric: true,
		words: optionWords("--quiet --silent --verbose", "--lines --bytes", ""),
	},
	"tail": {
		flags: "qv", values: "nc", numeric: true,
		words: optionWords("--quiet --silent --verbose", "--lines --bytes", ""),
	},
	"grep": {
		flags: "abcEFGHhIiLlnoPqRrsvwxyz", values: "ABCefm", numeric: true,
		words: optionWords("--text --byte-offset --count --extended-regexp --fixed-strings --basic-regexp "+
			"--perl-regexp --with-filename --no-filename --ignore-case --no-ignore-case --files-with-matches "+
			"--files-without-match --line-number --only-matching --quiet --silent --recursive --no-messages "+
			"--invert-match --word-regexp --line-regexp --null --null-data --line-buffered --initial-tab",
			"--after-context --before-context --regexp --file --max-count --include --exclude "+
				"--exclude-dir --include-dir --binary-files --label", "--color --colour --context"),
		check: checkGrepScope,
	},
	"rg": {
		flags: "nNisSwxlcovFPHIqaU0pu", values: "ABCefgmtTjMrEd", numeric: false,
		words: optionWords("--line-number --no-line-number --ignore-case --smart-case --case-sensitive "+
			"--word-regexp --line-regexp --files-with-matches --files-without-match --count --count-matches "+
			"--only-matching --invert-match --fixed-strings --no-fixed-strings --pcre2 --multiline "+
			"--multiline-dotall --hidden --no-hidden --no-ignore --files --type-list --heading --no-heading "+
			"--stats --json --vimgrep --column --trim --version --no-pre --null --no-messages --no-config "+
			"--with-filename --no-filename --no-follow --text --quiet --passthru",
			"--color --glob --iglob --type --type-not --max-count --max-depth --context --after-context "+
				"--before-context --regexp --file --replace --sort --sortr --encoding --max-columns "+
				"--max-filesize --threads", ""),
		check:  checkRipgrepScope,
		reason: "read-only ripgrep query",
	},
	"find": {
		noClusters: true, noTerminator: true, flags: "EPHsxd",
		words: optionWords("-empty -print -print0 -ls -prune -depth -xdev -mount -not -a -and -o -or -true -false -quit",
			"-name -iname -path -ipath -wholename -iwholename -regex -iregex -type -size -mtime -mmin -atime "+
				"-amin -ctime -cmin -newer -maxdepth -mindepth -perm -user -group -links -inum -samefile", ""),
	},
	"wc": {
		flags: "lwcmL",
		words: optionWords("--lines --words --bytes --chars --max-line-length", "", ""),
	},
	"pwd": {flags: "LP"},
	"file": {
		flags: "bhIikLNnr0",
		words: optionWords("--brief --mime --mime-type --mime-encoding --no-dereference --dereference --keep-going "+
			"--no-pad --no-buffer --raw --print0 --version", "", ""),
	},
	"stat": {
		flags: "Lnlqrsx",
		words: optionWords("--dereference --terse", "", ""),
	},
	"du": {
		flags: "abcghHkmPsx", values: "d",
		words: optionWords("--all --total --human-readable --summarize --apparent-size --bytes --one-file-system --no-dereference",
			"--max-depth --exclude --threshold --block-size", ""),
	},
	"tree": {
		flags: "aACcdDfFghinNpqrSstuvJX", ownValues: "LPI",
		words: optionWords("--dirsfirst --filesfirst --noreport --prune --gitignore --du --si --inodes --device "+
			"--matchdirs --ignore-case", "--filelimit --charset --timefmt --sort", ""),
		reason: "read-only tree listing",
	},
	"which": {flags: "as"},
	"date": {
		flags: "uR", attached: "I",
		words: optionWords("--utc --universal --rfc-email", "", "--iso-8601"),
		check: func(_ GuardrailPolicy, args parsedArgs, _ string) string {
			for _, operand := range args.operands {
				if !strings.HasPrefix(operand, "+") {
					return "date with an operand can set the system clock"
				}
			}
			return ""
		},
	},
	"dir": {}, // Windows
}

const (
	gitDiffFlags = "-p -u --patch -s --no-patch --raw --numstat --shortstat --summary --name-only --name-status " +
		"--patch-with-stat --compact-summary --check --full-index --binary --no-renames -w -b --ignore-all-space " +
		"--ignore-space-change --ignore-space-at-eol --ignore-blank-lines --ignore-cr-at-eol --minimal --patience " +
		"--histogram --no-ext-diff --no-textconv --pickaxe-all --pickaxe-regex -z -a --text -R -W " +
		"--function-context --exit-code --quiet --no-color --cc"
	gitDiffValues   = "-S -G --diff-filter --diff-algorithm --inter-hunk-context"
	gitDiffAttached = "--stat --dirstat --color --word-diff --color-words --abbrev --find-renames --find-copies --unified --relative"
	gitLogFlags     = "--oneline --graph --no-decorate --all --merges --no-merges --first-parent --reverse --follow " +
		"--date-order --topo-order --author-date-order --abbrev-commit --no-abbrev-commit --parents --children " +
		"--left-right --cherry-pick --cherry-mark --left-only --right-only -i --regexp-ignore-case -E " +
		"--extended-regexp -F --fixed-strings --perl-regexp --all-match --invert-grep --no-notes --boundary " +
		"--no-show-signature --full-history --simplify-merges -m -c"
	gitLogValues   = "--max-count --skip --since --after --until --before --author --committer --grep --date"
	gitLogAttached = "--decorate --branches --tags --remotes --pretty --format"
)

// readOnlyGitSubcommands are the git subcommands that may run without
// approval in the forms their spec lists.
var readOnlyGitSubcommands = map[string]commandSpec{
	"status": {
		noClusters: true, flags: "sbz", attached: "u",
		words: optionWords("-sb -bs --short --branch --long --ahead-behind --no-ahead-behind --renames --no-renames --show-stash",
			"", "--porcelain --untracked-files --ignored"),
	},
	"diff": {
		noClusters: true, attached: "UMC",
		words: optionWords(gitDiffFlags+" --cached --staged --merge-base", gitDiffValues, gitDiffAttached),
		check: checkGitPatch("diff"),
	},
	"log": {
		noClusters: true, attached: "UMC", values: "nL", numeric: true,
		words: optionWords(gitDiffFlags+" "+gitLogFlags, gitDiffValues+" "+gitLogValues, gitDiffAttached+" "+gitLogAttached),
		check: checkGitPatch("log"),
	},
	"show": {
		noClusters: true, attached: "UMC", values: "n", numeric: true,
		words: optionWords(gitDiffFlags+" "+gitLogFlags, gitDiffValues+" "+gitLogValues, gitDiffAttached+" "+gitLogAttached),
		check: checkGitPatch("show"),
	},
	"blame": {
		noClusters: true, flags: "ltswefnpc", values: "L", attached: "MC",
		words: optionWords("--porcelain --line-porcelain --show-email --show-name --show-number --reverse --root "+
			"--first-parent --no-textconv", "--date --since --ignore-rev", "--abbrev"),
	},
	"branch": {
		noClusters: true, flags: "var",
		words: optionWords("-vv --list --all --remotes --verbose --show-current --no-color", "", ""),
		check: noOperands("git branch with a name can create or change a branch"),
	},
	"remote": {
		noClusters: true, flags: "v",
		words: optionWords("--verbose", "", ""),
		check: noOperands("git remote with arguments can change where code is fetched from or pushed to"),
	},
}

// readOnlyGoSubcommands are the go toolchain subcommands that may run without
// approval in the forms their spec lists. test, vet, build and fmt are absent
// on purpose: they compile, execute, or rewrite repository code. go list
// accepts every build flag, so only its observational ones are listed.
var readOnlyGoSubcommands = map[string]commandSpec{
	"version": {
		noClusters: true, words: optionWords("-m -v", "", ""),
		reason: "go toolchain check",
	},
	"env": {
		noClusters: true,
		check: func(_ GuardrailPolicy, args parsedArgs, _ string) string {
			for _, operand := range args.operands {
				if !goEnvKeyPattern.MatchString(operand) {
					return "go env accepts only bare variable names without approval"
				}
			}
			return ""
		},
		reason: "go env observational query",
	},
	"list": {
		noClusters: true,
		words:      optionWords("-m -deps -test -e -find", "-tags -mod -f", "-json"),
		check:      checkGoList,
		reason:     "go list observational query",
	},
}

// goEnvKeyPattern matches a bare Go environment variable name such as
// GOPROXY or GO111MODULE.
var goEnvKeyPattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

func noOperands(reason string) func(GuardrailPolicy, parsedArgs, string) string {
	return func(_ GuardrailPolicy, args parsedArgs, _ string) string {
		if len(args.operands) > 0 {
			return reason
		}
		return ""
	}
}

// gitBuiltinPretty are the pretty formats that cannot be redefined by
// repository configuration. A user-defined format name can expand to a
// signature placeholder, which launches the configured verification program.
var gitBuiltinPretty = map[string]bool{
	"": true, "oneline": true, "short": true, "medium": true, "full": true,
	"fuller": true, "reference": true, "raw": true, "email": true,
}

// gitPatchOptions make git print file content. gitSummaryOptions print names
// or counts instead of the patch that diff and show default to.
var (
	gitPatchOptions = []string{"-p", "-u", "--patch", "--patch-with-stat", "-U", "--unified", "-c", "--cc", "-L",
		"--word-diff", "--color-words", "-W", "--function-context", "--binary", "--full-index"}
	gitSummaryOptions = []string{"--stat", "--numstat", "--shortstat", "--dirstat", "--summary", "--compact-summary",
		"--name-only", "--name-status", "--raw", "--no-patch", "-s", "--quiet"}
)

func printsGitPatch(sub string, args parsedArgs) bool {
	return args.has(gitPatchOptions...) || (sub != "log" && !args.has(gitSummaryOptions...))
}

func checkGitPatch(sub string) func(GuardrailPolicy, parsedArgs, string) string {
	return func(p GuardrailPolicy, args parsedArgs, root string) string {
		if reason := checkGitPretty(args); reason != "" {
			return reason
		}
		if sub == "diff" && len(args.operands) > 1 && len(repositoryConfigFiles(root)) == 0 {
			return "git diff outside a repository compares arbitrary files"
		}
		if !p.RequireApprovalForSecretReads || !printsGitPatch(sub, args) {
			return ""
		}
		if sub == "log" && !args.has("-L") {
			// Limiting log by path also changes which commits it lists, so
			// the exclusions diff and show run with do not work here.
			return "git log with patches can print likely secret files"
		}
		blobs := 0
		for _, operand := range args.operands {
			if strings.Contains(operand, ":") {
				blobs++
			}
		}
		if blobs > 0 && blobs < len(args.operands) {
			return "git " + sub + " with both files and revisions can print likely secret files"
		}
		return ""
	}
}

func checkGitPretty(args parsedArgs) string {
	for _, name := range []string{"--pretty", "--format"} {
		if value, ok := args.options[name]; ok && !gitBuiltinPretty[value] {
			return name + " with a custom format requires approval"
		}
	}
	return ""
}

func checkGoList(_ GuardrailPolicy, args parsedArgs, _ string) string {
	if mode, ok := args.options["-mod"]; ok && mode != "readonly" && mode != "vendor" {
		return "go list -mod=" + mode + " can modify go.mod or go.sum"
	}
	for _, operand := range args.operands {
		if strings.Contains(operand, "@") {
			return "go list with a version query contacts the module proxy"
		}
	}
	return effectiveGoFlagsReason()
}

// effectiveGoFlagsReason inspects GOFLAGS, which the go command applies to
// every invocation from the environment or from its persistent config file. A
// flag there that would need approval on the command line needs it here too.
func effectiveGoFlagsReason() string {
	flags, set := os.LookupEnv("GOFLAGS")
	if !set || flags == "" {
		path := os.Getenv("GOENV")
		if path == "off" {
			return ""
		}
		if path == "" {
			dir, err := os.UserConfigDir()
			if err != nil {
				return ""
			}
			path = filepath.Join(dir, "go", "env")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "" // no persistent go configuration
		}
		for _, line := range strings.Split(string(data), "\n") {
			if value, ok := strings.CutPrefix(strings.TrimSpace(line), "GOFLAGS="); ok {
				flags = value
			}
		}
	}
	for _, field := range strings.Fields(flags) {
		name, value, _ := strings.Cut(strings.Trim(field, `"'`), "=")
		switch "-" + strings.TrimLeft(name, "-") {
		case "-tags", "-trimpath", "-buildvcs", "-v", "-modcacherw", "-race", "-p", "-count":
		case "-mod":
			if value != "readonly" && value != "vendor" {
				return "GOFLAGS sets -mod=" + value + ", which can modify go.mod or go.sum"
			}
		default:
			return "GOFLAGS sets " + name + ", which is not a reviewed read-only flag"
		}
	}
	return ""
}

const recursiveContentReason = "a recursive content search can print likely secret files; the grep tool skips them"

func checkGrepScope(p GuardrailPolicy, args parsedArgs, root string) string {
	if args.has("-R") {
		return "grep -R can follow links out of the workspace"
	}
	if p.RequireApprovalForSecretReads && args.has("-r", "--recursive") {
		return recursiveContentReason
	}
	return ""
}

func checkRipgrepScope(p GuardrailPolicy, args parsedArgs, root string) string {
	if !p.RequireApprovalForSecretReads || args.has("--files", "--type-list", "--version") {
		return ""
	}
	paths := args.operands
	if !args.has("-e", "--regexp", "-f", "--file") && len(paths) > 0 {
		paths = paths[1:]
	}
	if len(paths) == 0 {
		return recursiveContentReason
	}
	for _, path := range paths {
		info, err := os.Stat(filepath.Join(root, path))
		if err != nil || !info.Mode().IsRegular() {
			return recursiveContentReason
		}
	}
	return ""
}

// commandPlan is the single parsed form of a run_command line that both the
// approval decision and execution use.
type commandPlan struct {
	class CommandClass
	// argv is set only when the line is a plain word list that a reviewed
	// spec fully covers. Such a command runs directly, without a shell; any
	// other line runs through the platform shell exactly as written.
	argv []string
	// env holds overrides that keep configuration-named helpers from running.
	env []string
}

// reviewedCommand resolves the spec for a word list and parses it. spec is
// nil when the program or subcommand is not on the read-only list.
func reviewedCommand(fields []string) (spec *commandSpec, args parsedArgs, reason string) {
	var found commandSpec
	var ok bool
	rest := fields[1:]
	switch fields[0] {
	case "git":
		if len(fields) > 1 {
			found, ok = readOnlyGitSubcommands[fields[1]]
			rest = fields[2:]
		}
		if !ok {
			return nil, args, "git subcommand can modify the repository"
		}
		if found.reason == "" {
			found.reason = "read-only git subcommand"
		}
	case "go":
		if len(fields) > 1 {
			found, ok = readOnlyGoSubcommands[fields[1]]
			rest = fields[2:]
		}
		if !ok {
			return nil, args, "go subcommand can execute repository code, write files, or fetch modules"
		}
	default:
		if found, ok = readOnlyCommands[fields[0]]; !ok {
			return nil, args, "not an allowlisted read-only command"
		}
		if found.reason == "" {
			found.reason = "allowlisted read-only command"
		}
	}
	args, reason = found.parse(rest)
	if reason != "" {
		return nil, args, strings.TrimSpace(fields[0]+" "+subcommandLabel(fields)) + ": " + reason
	}
	return &found, args, ""
}

func subcommandLabel(fields []string) string {
	if (fields[0] == "git" || fields[0] == "go") && len(fields) > 1 {
		return fields[1]
	}
	return ""
}

// planCommand classifies one line and, when its shape is fully reviewed,
// returns the exact argument vector and environment it must run with. The
// argument vector is returned even when the verdict is ask for a reason
// outside the command's shape (a secret operand, say), so an approved
// read-only command keeps the same helper suppression as an automatic one.
func (p GuardrailPolicy) planCommand(body, root string) commandPlan {
	ask := func(reason string) commandPlan {
		return commandPlan{class: CommandClass{VerdictAsk, reason}}
	}
	cmdline := strings.TrimSpace(body)
	if cmdline == "" {
		return ask("empty command")
	}
	if strings.ContainsAny(cmdline, "\n\r") {
		return ask("multiple lines")
	}
	if strings.ContainsAny(cmdline, "|;&<>`$\\%^!()") {
		return ask("shell metacharacters (pipes, redirects, chaining, or substitution)")
	}
	if strings.ContainsAny(cmdline, "*?[]{}") {
		return ask("shell wildcard expansion requires approval")
	}
	// Auto-approval must not attempt to partially emulate shell quote removal.
	// Embedded or outer quotes can concatenate tokens into a different logical
	// path at execution time (for example i""d_rsa). A quoted command is still
	// available after explicit approval, but it is never silently executed.
	if strings.ContainsAny(cmdline, "\"'") {
		return ask("quoted arguments require approval")
	}
	fields := strings.Fields(cmdline)
	prog := fields[0]
	if reason, ok := riskyPrograms[prog]; ok {
		return ask(prog + ": " + reason)
	}
	if strings.ContainsAny(prog, "/\\") {
		return ask("explicit program path (not an allowlisted command)")
	}
	spec, args, reason := reviewedCommand(fields)
	if spec == nil {
		return ask(reason)
	}
	plan := commandPlan{argv: hardenedArgv(fields)}
	if prog == "git" && p.RequireApprovalForSecretReads {
		plan.argv = excludeSecretPatches(plan.argv, fields[1], args, root)
	}
	if prog == "git" || prog == "go" {
		plan.env = gitHardenedEnv()
	}
	plan.class = p.classifyReviewed(fields, spec, args, root)
	return plan
}

// classifyReviewed applies the checks that depend on argument values and on
// the workspace rather than on the command's shape.
func (p GuardrailPolicy) classifyReviewed(fields []string, spec *commandSpec, args parsedArgs, root string) CommandClass {
	if spec.check != nil {
		if reason := spec.check(p, args, root); reason != "" {
			return CommandClass{VerdictAsk, reason}
		}
	}
	if fields[0] == "git" && gitReadsWorkingTree[fields[1]] {
		if reason := repositoryConfigReason(root); reason != "" {
			return CommandClass{VerdictAsk, reason}
		}
	}
	for _, f := range fields[1:] {
		for _, value := range argumentPathReadings(fields[0], f) {
			if looksLikePathEscape(value, root) {
				return CommandClass{VerdictAsk, "argument " + f + " is outside the workspace"}
			}
			if p.BlockSymlinkEscape && pathResolvesOutsideWorkspace(value, root) {
				return CommandClass{VerdictAsk, "argument " + f + " resolves outside the workspace"}
			}
			if p.RequireApprovalForSecretReads && pathNamesSecret(value, root) {
				return CommandClass{VerdictAsk, "reads a likely secret file (" + value + ")"}
			}
		}
	}
	return CommandClass{VerdictAuto, spec.reason}
}

// argumentPathReadings returns every string inside one argument that the
// program could treat as a path. Git additionally names files as
// "<revision>:<path>" and "-L<range>:<path>", so the part after each colon is
// a reading of its own there.
func argumentPathReadings(prog, arg string) []string {
	var readings []string
	for _, value := range flagPathCandidates(arg) {
		if value == "" {
			continue
		}
		readings = append(readings, value)
		if prog != "git" {
			continue
		}
		for rest := value; ; {
			_, after, ok := strings.Cut(rest, ":")
			if !ok {
				break
			}
			// A leading slash after the colon anchors at the repository root.
			if path := strings.TrimLeft(after, "/"); path != "" {
				readings = append(readings, path)
			}
			rest = after
		}
	}
	return readings
}

// pathNamesSecret applies IsSecretPath to the path as written and to the file
// it resolves to, so an innocently named link does not hide its target.
func pathNamesSecret(path, root string) bool {
	if IsSecretPath(path) {
		return true
	}
	rootResolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(root, path))
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(rootResolved, resolved)
	if err != nil {
		return IsSecretPath(resolved)
	}
	return IsSecretPath(rel)
}

// hardenedArgv returns the argument vector to execute for a reviewed command.
// The added flags go directly after the subcommand, before any "--", and are
// added unconditionally: the options that would undo them are not on the
// reviewed list.
func hardenedArgv(fields []string) []string {
	var extra []string
	switch fields[0] {
	case "git":
		extra = gitHardeningFlags[fields[1]]
	case "go":
		if fields[1] == "list" {
			// go list stamps main packages with version-control metadata by
			// running git in the repository; an observational query does not
			// need it.
			extra = []string{"-buildvcs=false"}
		}
	}
	if len(extra) == 0 {
		return append([]string(nil), fields...)
	}
	argv := make([]string, 0, len(fields)+len(extra))
	argv = append(argv, fields[:2]...)
	argv = append(argv, extra...)
	return append(argv, fields[2:]...)
}

// excludeSecretPatches limits a patch printed by git diff or git show to files
// that are not likely secrets. Named blobs ("HEAD:path") need no limit, since
// each is checked by name. Without a "--" in the line, git itself treats the
// first operand that is an existing file as the start of the paths; the
// separator goes to that same place.
func excludeSecretPatches(argv []string, sub string, args parsedArgs, root string) []string {
	if (sub != "diff" && sub != "show") || !printsGitPatch(sub, args) {
		return argv
	}
	for _, operand := range args.operands {
		if strings.Contains(operand, ":") {
			return argv
		}
	}
	separator := slices.Index(argv, "--")
	if separator < 0 {
		separator = len(argv)
		for i, operand := range args.operands {
			if _, err := os.Lstat(filepath.Join(root, operand)); err != nil {
				continue
			}
			// Operands may be interleaved with options; find this one from
			// the end, where only operands can follow it.
			if at := len(argv) - len(args.operands) + i; at >= 0 && argv[at] == operand {
				separator = at
				break
			}
			// Options after a path: leave the order alone and let git report
			// the ambiguity instead of printing an unlimited patch.
			break
		}
		argv = slices.Insert(argv, separator, "--")
	}
	return append(argv, secretPathspecs...)
}

// secretPathspecs expresses IsSecretPath as git exclusions.
var secretPathspecs = buildSecretPathspecs()

func buildSecretPathspecs() []string {
	patterns := []string{".env", ".env.*", ".netrc", ".npmrc", ".pypirc"}
	for _, ext := range secretExtensions {
		patterns = append(patterns, "*"+ext)
	}
	for _, id := range secretIdentityNames {
		patterns = append(patterns, id, id+".*")
	}
	for _, word := range []string{"password", "passwd", "secret", "token", "credential", "apikey", "api?key"} {
		for _, form := range []string{word, word + "s"} {
			patterns = append(patterns, form, form+"[-_. ]*", "*[-_. ]"+form, "*[-_. ]"+form+"[-_. ]*")
		}
	}
	specs := make([]string, 0, len(patterns)+len(secretDirs))
	for _, pattern := range patterns {
		specs = append(specs, ":(top,exclude,glob,icase)**/"+pattern)
	}
	for _, dir := range slices.Sorted(maps.Keys(secretDirs)) {
		specs = append(specs, ":(top,exclude,glob,icase)**/"+dir+"/**")
	}
	return specs
}

// shellLine renders the argument vector for a POSIX shell.
func (c commandPlan) shellLine() string {
	words := make([]string, len(c.argv))
	for i, arg := range c.argv {
		words[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
	}
	return strings.Join(words, " ")
}

// runsDirectly reports whether a planned command executes from its argument
// vector. "dir" exists only inside the Windows command interpreter.
func (c commandPlan) runsDirectly() bool {
	return len(c.argv) > 0 && (runtime.GOOS != "windows" || c.argv[0] != "dir")
}

// gitHardeningFlags disable attribute-assigned and configured diff helpers,
// and keep git from opening submodules, whose own configuration the
// environment overrides do not reach.
var gitHardeningFlags = map[string][]string{
	"diff":   {"--no-ext-diff", "--no-textconv", "--ignore-submodules=dirty"},
	"show":   {"--no-ext-diff", "--no-textconv"},
	"log":    {"--no-ext-diff", "--no-textconv"},
	"blame":  {"--no-textconv"},
	"status": {"--ignore-submodules=dirty"},
}

// gitReadsWorkingTree lists the read-only subcommands that convert working
// tree content, and so run configured clean filters.
var gitReadsWorkingTree = map[string]bool{"status": true, "diff": true, "blame": true}

// gitReadOnlyConfigOverrides neutralizes configuration keys that name an
// executable helper and that a genuinely read-only invocation never needs. A
// supplied working tree can set these in its accompanying .git/config (a
// normal clone never transports .git/config, but a full checkout handed to
// the agent can carry a modified one).
//
// diff.external is deliberately not here: an empty override value still counts
// as "external diff configured" and git fails the whole command, so it is
// neutralized with --no-ext-diff (gitHardeningFlags). filter.<name> helpers
// cannot be overridden without knowing the name, and dropping one changes what
// git reports, so they ask instead (repositoryConfigReason).
var gitReadOnlyConfigOverrides = [][2]string{
	{"core.fsmonitor", ""},
	{"core.hooksPath", os.DevNull},
	{"core.pager", "cat"},
	{"interactive.diffFilter", ""},
	{"log.showSignature", "false"},
	{"format.pretty", "medium"},
	{"diff.submodule", "short"},
	{"status.submoduleSummary", "false"},
	{"gpg.program", "false"},
	{"gpg.openpgp.program", "false"},
	{"gpg.x509.program", "false"},
	{"gpg.ssh.program", "false"},
}

// repositoryHelperConfig matches configuration in a repository's own config
// file that either names a content filter, pulls in another config file that
// could, or points the working tree somewhere else.
var repositoryHelperConfig = regexp.MustCompile(`(?i)\[\s*(filter|include|includeif)\b|\bworktree\s*=`)

const maxRepositoryConfigBytes = 1 << 20

// repositoryConfigReason explains why the repository's own configuration makes
// a working-tree read unsafe to run automatically, or returns "". It reads the
// config files directly instead of running git, so it is cheap enough for the
// approval decision. The user's global configuration is trusted and ignored.
func repositoryConfigReason(root string) string {
	for _, path := range repositoryConfigFiles(root) {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if !info.Mode().IsRegular() || info.Size() > maxRepositoryConfigBytes {
			return "the repository's git configuration could not be checked"
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "the repository's git configuration could not be checked"
		}
		if repositoryHelperConfig.Match(data) {
			return "the repository's git configuration can run a program or redirect the working tree"
		}
	}
	return ""
}

// repositoryConfigFiles returns every repository-scoped config file git could
// read when started in root. git walks up from root and skips directories that
// only look like a repository; rather than reproduce that judgement, this
// collects the candidates of every ancestor.
func repositoryConfigFiles(root string) []string {
	dir, err := filepath.Abs(root)
	if err != nil {
		return nil
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	var files []string
	for {
		for _, gitDir := range gitDirectoryCandidates(dir) {
			files = append(files, filepath.Join(gitDir, "config"), filepath.Join(gitDir, "config.worktree"))
			if data, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
				common := resolveFrom(gitDir, strings.TrimSpace(string(data)))
				files = append(files, filepath.Join(common, "config"), filepath.Join(common, "config.worktree"))
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return files
		}
		dir = parent
	}
}

// gitDirectoryCandidates returns what git might accept as the git directory
// for dir: a .git directory, the target of a .git file, and dir itself when it
// could be a bare repository.
func gitDirectoryCandidates(dir string) []string {
	var candidates []string
	dotGit := filepath.Join(dir, ".git")
	if info, err := os.Stat(dotGit); err == nil {
		if info.IsDir() {
			candidates = append(candidates, dotGit)
		} else if data, err := os.ReadFile(dotGit); err == nil {
			if target, ok := strings.CutPrefix(string(data), "gitdir:"); ok {
				candidates = append(candidates, resolveFrom(dir, strings.TrimSpace(target)))
			}
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "HEAD")); err == nil {
		candidates = append(candidates, dir)
	}
	return candidates
}

func resolveFrom(base, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(base, path)
}
