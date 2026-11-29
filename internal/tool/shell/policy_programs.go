package shell

import (
	"slices"
	"strings"
)

// wrapperOptions lists, per wrapper command, the options that consume the next word.
var wrapperOptions = map[string]map[string]bool{
	"nice":       {"-n": true, "--adjustment": true},
	"nohup":      {},
	"time":       {},
	"builtin":    {},
	"exec":       {"-a": true},
	"xargs":      {"-I": true, "-L": true, "-n": true, "-P": true, "-s": true, "-d": true, "-E": true, "-a": true, "--max-args": true, "--max-procs": true, "--delimiter": true, "--arg-file": true, "--replace": true, "--max-lines": true, "--max-chars": true, "--eof": true},
	"stdbuf":     {"-i": true, "-o": true, "-e": true},
	"caffeinate": {"-w": true, "-t": true},
	"sudo":       {"-u": true, "-g": true, "-C": true, "-h": true, "-p": true, "-U": true, "-r": true, "-t": true, "-T": true, "-D": true, "--user": true, "--group": true, "--host": true, "--prompt": true, "--chdir": true},
	"doas":       {"-u": true, "-C": true},
	"timeout":    {"-s": true, "-k": true, "--signal": true, "--kill-after": true},
	"command":    {},
}

var shellPrograms = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "fish": true}

// interpreterSpec describes an interpreter's options so the policy can tell
// whether it runs a script argument, inline code, or code read from stdin.
type interpreterSpec struct {
	// valueShort lists short options whose value is the rest of the word or,
	// when that is empty, the next word.
	valueShort string
	// attachedShort lists short options whose value can only be the rest of
	// the word.
	attachedShort string
	// codeShort lists short options that take the program from an argument
	// or module instead of stdin.
	codeShort string
	// stdinShort is a short flag that forces reading the program from stdin.
	stdinShort byte
	// plusOptions is set when options may also start with "+".
	plusOptions bool
	valueLong   []string
	codeLong    []string
}

var shellInterpreter = interpreterSpec{valueShort: "oO", codeShort: "c", stdinShort: 's', plusOptions: true, valueLong: []string{"--rcfile", "--init-file"}}

// interpreters run code from stdin when they get no script argument.
var interpreters = map[string]interpreterSpec{
	"sh": shellInterpreter, "bash": shellInterpreter, "zsh": shellInterpreter, "dash": shellInterpreter, "ksh": shellInterpreter,
	"fish":      {valueShort: "Cdlo", codeShort: "c", valueLong: []string{"--init-command", "--debug", "--debug-output", "--profile", "--profile-startup", "--features"}, codeLong: []string{"--command"}},
	"python":    {valueShort: "WX", codeShort: "cm", valueLong: []string{"--check-hash-based-pycs"}},
	"python3":   {valueShort: "WX", codeShort: "cm", valueLong: []string{"--check-hash-based-pycs"}},
	"node":      {valueShort: "rC", codeShort: "ep", valueLong: []string{"--require", "--import", "--loader", "--experimental-loader", "--input-type", "--conditions", "--title", "--env-file"}, codeLong: []string{"--eval", "--print"}},
	"perl":      {valueShort: "I", attachedShort: "0CdDFilmMx", codeShort: "eE"},
	"ruby":      {valueShort: "CEIr", attachedShort: "0FiKTWx", codeShort: "e"},
	"php":       {valueShort: "cdztS", codeShort: "rBREFf"},
	"osascript": {valueShort: "ls", codeShort: "e"},
}

// nested checks the commands an invocation runs on its behalf. It reports
// true when it fully handled the invocation.
func (a *assessor) nested(inv invocation, ctx callContext) bool {
	args := inv.args
	switch {
	case inv.base == "eval":
		values := make([]string, 0, len(args)-1)
		for _, x := range args[1:] {
			if !x.literal {
				a.ask("Runs code that is only known at run time", inv.display(), nil)
				return true
			}
			values = append(values, x.value)
		}
		a.script(strings.Join(values, " "), ctx.stdinPiped)
		return true
	case shellPrograms[inv.base]:
		script, ok := shellScriptArg(args)
		if !ok {
			return false
		}
		if !script.literal {
			a.ask("Runs a script that is only known at run time", inv.display(), nil)
		} else {
			a.script(script.value, ctx.stdinPiped)
		}
		return true
	case inv.base == "env":
		return a.env(inv, ctx)
	case inv.base == "find":
		return a.find(inv, ctx)
	}
	options, ok := wrapperOptions[inv.base]
	if !ok {
		return false
	}
	if inv.base == "command" && hasAnyOption(args, "-v", "-V") {
		return true
	}
	start := skipOptions(args, 1, options)
	if inv.base == "timeout" && start < len(args) {
		start++ // duration
	}
	inner := args[start:]
	if inv.base == "sudo" || inv.base == "doas" {
		a.ask("Runs with administrator privileges", inv.display(), nil)
		a.invocation(inner, ctx)
		return true
	}
	if len(inner) == 0 {
		if inv.base == "xargs" {
			return true // xargs defaults to echo
		}
		return false
	}
	if inv.base == "xargs" {
		// xargs appends words read from stdin, so the inner program gets
		// arguments the policy cannot see.
		ctx = callContext{stdinPiped: true, runtimeArgs: true}
	}
	a.invocation(inner, ctx)
	return true
}

// shellScriptArg returns the script passed with -c, if any.
func shellScriptArg(args []arg) (arg, bool) {
	hasC := false
	for i := 1; i < len(args); i++ {
		x := args[i]
		if !x.literal {
			return x, hasC
		}
		switch {
		case x.value == "--":
			if hasC && i+1 < len(args) {
				return args[i+1], true
			}
			return arg{}, false
		case x.value == "-o" || x.value == "+o" || x.value == "--rcfile" || x.value == "--init-file":
			i++
		case strings.HasPrefix(x.value, "--"):
		case strings.HasPrefix(x.value, "-") || strings.HasPrefix(x.value, "+"):
			if strings.Contains(x.value[1:], "c") {
				hasC = true
			}
		default:
			return x, hasC
		}
	}
	return arg{}, false
}

func (a *assessor) env(inv invocation, ctx callContext) bool {
	args := inv.args
	i := 1
options:
	for ; i < len(args); i++ {
		x := args[i]
		if !x.literal {
			a.ask("Argument is only known at run time", inv.display(), nil)
			return true
		}
		v := x.value
		switch {
		case v == "--":
			i++
			break options
		case v == "-S" || strings.HasPrefix(v, "--split-string") || (strings.HasPrefix(v, "-") && !strings.HasPrefix(v, "--") && strings.Contains(v, "S")):
			a.ask("Runs a command string that cannot be inspected", inv.display(), nil)
			return true
		case v == "-u" || v == "--unset" || v == "-C" || v == "--chdir":
			i++
		case strings.HasPrefix(v, "-"):
		case strings.Contains(v, "="):
			if name, _, _ := strings.Cut(v, "="); hijacksExecution(name) {
				a.ask("Changes "+name+", which controls what programs run", "", nil)
			}
		default:
			break options
		}
	}
	if i >= len(args) {
		return false
	}
	a.invocation(args[i:], ctx)
	return true
}

// find checks commands run by -exec and similar actions separately from find.
// The commands get file names in place of {}, which are only known at run
// time, and inherit find's standard input.
func (a *assessor) find(inv invocation, ctx callContext) bool {
	args := inv.args
	var outer []arg
	found := false
	for i := 0; i < len(args); i++ {
		switch args[i].value {
		case "-exec", "-execdir", "-ok", "-okdir":
			found = true
			j := i + 1
			for j < len(args) && args[j].value != ";" && args[j].value != "+" {
				j++
			}
			a.invocation(args[i+1:j], callContext{stdinPiped: ctx.stdinPiped, runtimeArgs: true})
			i = j
		default:
			outer = append(outer, args[i])
		}
	}
	if !found {
		return false
	}
	a.invocation(outer, callContext{stdinPiped: ctx.stdinPiped, runtimeArgs: ctx.runtimeArgs})
	return true
}

// skipOptions returns the index of the first non-option word at or after i.
func skipOptions(args []arg, i int, withValue map[string]bool) int {
	for ; i < len(args); i++ {
		x := args[i]
		if !x.literal || !strings.HasPrefix(x.value, "-") || x.value == "-" {
			return i
		}
		if x.value == "--" {
			return i + 1
		}
		if withValue[x.value] {
			i++
		}
	}
	return i
}

func hasAnyOption(args []arg, options ...string) bool {
	return hasArg(args, argIs(options...))
}

// hasShortFlag reports whether a short option cluster such as -rf holds flag.
func hasShortFlag(args []arg, flag byte) bool {
	for _, x := range args[1:] {
		v := x.value
		if x.literal && len(v) > 1 && v[0] == '-' && v[1] != '-' && strings.IndexByte(v[1:], flag) >= 0 {
			return true
		}
	}
	return false
}

func hasArg(args []arg, match func(string) bool) bool {
	for _, x := range args[1:] {
		if x.literal && match(x.value) {
			return true
		}
	}
	return false
}

func argIs(values ...string) func(string) bool {
	return func(v string) bool { return slices.Contains(values, v) }
}

func argHasPrefix(prefix string) func(string) bool {
	return func(v string) bool { return strings.HasPrefix(v, prefix) }
}

func subcommand(args []arg) string {
	if len(args) > 1 && args[1].literal {
		return args[1].value
	}
	return ""
}

// highRisk returns why an invocation is dangerous enough to confirm every
// time, even when an allow rule covers it.
func highRisk(inv invocation, piped bool) string {
	args := inv.args
	switch inv.base {
	case "rm":
		if hasShortFlag(args, 'r') || hasShortFlag(args, 'R') || hasAnyOption(args, "--recursive") {
			return "Deletes files recursively"
		}
		if hasArg(args, argIs("/", "/*", "~", "~/", "~/*", "*", ".", "..")) {
			return "Deletes broad paths"
		}
	case "sudo", "doas", "su", "pkexec":
		return "Runs with administrator privileges"
	case "dd":
		return "Writes raw data to disks or files"
	case "fdisk", "sfdisk", "gdisk", "parted", "wipefs", "diskutil":
		return "Modifies disks or partitions"
	case "shred":
		return "Destroys file contents irreversibly"
	case "shutdown", "reboot", "halt", "poweroff":
		return "Shuts down or restarts the machine"
	case "chmod", "chown", "chgrp":
		if hasShortFlag(args, 'R') || hasAnyOption(args, "--recursive") {
			return "Changes ownership or permissions recursively"
		}
	case "kill":
		if hasArg(args, argIs("-1")) && !hasAnyOption(args, "-l", "-L") {
			return "Signals every process"
		}
	case "crontab":
		if hasShortFlag(args, 'r') {
			return "Removes all cron jobs"
		}
	case "git":
		if reason := gitRisk(args); reason != "" {
			return reason
		}
	case "kubectl":
		if subcommand(args) == "delete" {
			return "Deletes cluster resources"
		}
	case "terraform", "tofu":
		if subcommand(args) == "destroy" {
			return "Destroys infrastructure"
		}
	case "docker", "podman":
		if len(args) > 2 && (args[1].value == "system" || args[1].value == "volume") && (args[2].value == "prune" || args[2].value == "rm") {
			return "Deletes containers, images or volumes"
		}
	case "rsync":
		if hasArg(args, argHasPrefix("--delete")) {
			return "Deletes files at the destination"
		}
	}
	if strings.HasPrefix(inv.base, "mkfs") || strings.HasPrefix(inv.base, "newfs") {
		return "Formats a disk"
	}
	if spec, ok := interpreters[inv.base]; ok && piped && spec.readsStdin(inv) {
		return "Runs code read from standard input"
	}
	if inv.hasRuntimeArgs() && riskDependsOnArgs(args) {
		return "Arguments of a potentially destructive command are only known at run time"
	}
	return ""
}

// riskDependsOnArgs reports whether highRisk could flag the program with
// other arguments, so arguments only known at run time must be confirmed.
func riskDependsOnArgs(args []arg) bool {
	sub := func() (string, bool) {
		if len(args) < 2 {
			return "", true
		}
		return args[1].value, args[1].literal
	}
	switch args[0].value {
	case "rm", "chmod", "chown", "chgrp", "kill", "crontab", "rsync":
		return true
	case "git":
		v, ok := sub()
		return !ok || gitRiskySubcommands[v]
	case "kubectl":
		v, ok := sub()
		return !ok || v == "delete"
	case "terraform", "tofu":
		v, ok := sub()
		return !ok || v == "destroy"
	case "docker", "podman":
		v, ok := sub()
		return !ok || v == "system" || v == "volume"
	}
	return false
}

// readsStdin reports whether the interpreter may read its program from
// stdin: it has no script argument, inline code option, or module option.
// Arguments only known at run time could expand to nothing, so they count
// as reading stdin.
func (s interpreterSpec) readsStdin(inv invocation) bool {
	args := inv.args
	for i := 1; i < len(args); i++ {
		x := args[i]
		if !x.literal {
			return true
		}
		v := x.value
		switch {
		case v == "-":
			return true
		case v == "--":
			return i+1 >= len(args) || !args[i+1].literal
		case strings.HasPrefix(v, "--"):
			name, _, hasValue := strings.Cut(v, "=")
			if slices.Contains(s.codeLong, name) {
				return false
			}
			if slices.Contains(s.valueLong, name) && !hasValue {
				i++
			}
		case len(v) > 1 && (v[0] == '-' || v[0] == '+' && s.plusOptions):
			for j := 1; j < len(v); j++ {
				c := v[j]
				if strings.IndexByte(s.codeShort, c) >= 0 {
					return false
				}
				if s.stdinShort != 0 && c == s.stdinShort {
					return true
				}
				if strings.IndexByte(s.attachedShort, c) >= 0 {
					break
				}
				if strings.IndexByte(s.valueShort, c) >= 0 {
					if j == len(v)-1 {
						i++
					}
					break
				}
			}
		default:
			return false // a script file
		}
	}
	return true
}

var gitRiskySubcommands = map[string]bool{
	"push": true, "reset": true, "clean": true, "checkout": true, "restore": true,
	"branch": true, "stash": true, "filter-branch": true, "filter-repo": true,
}

func gitRisk(args []arg) string {
	switch subcommand(args) {
	case "push":
		if hasShortFlag(args, 'f') || hasShortFlag(args, 'd') || hasAnyOption(args, "--force", "--mirror", "--delete", "--prune") ||
			hasArg(args, argHasPrefix("--force-with-lease")) || hasArg(args[1:], func(v string) bool { return strings.HasPrefix(v, "+") || strings.HasPrefix(v, ":") }) {
			return "Rewrites or deletes remote history"
		}
	case "reset":
		if hasAnyOption(args, "--hard", "--merge", "--keep") {
			return "Discards local changes"
		}
	case "clean":
		if hasShortFlag(args, 'f') || hasAnyOption(args, "--force") {
			return "Deletes untracked files"
		}
	case "checkout", "restore":
		if hasArg(args, argIs(".", ":/")) || hasAnyOption(args, "-f", "--force") {
			return "Discards local changes"
		}
	case "branch":
		if hasShortFlag(args, 'D') || (hasAnyOption(args, "-d", "--delete") && hasAnyOption(args, "-f", "--force")) {
			return "Deletes a branch"
		}
	case "stash":
		if len(args) > 2 && (args[2].value == "drop" || args[2].value == "clear") {
			return "Deletes stashed changes"
		}
	case "filter-branch", "filter-repo":
		return "Rewrites repository history"
	}
	return ""
}

// readOnlySpec describes a built-in command that runs without approval.
type readOnlySpec struct {
	// forbidden lists options that write files or run programs. A long
	// option also matches its "--name=value" form and its abbreviations,
	// which getopt-style parsers accept.
	forbidden []string
	// forbiddenShort lists short flags that are forbidden inside clusters.
	forbiddenShort string
}

var readOnlyPrograms = map[string]readOnlySpec{
	"ls": {}, "pwd": {}, "echo": {}, "cat": {}, "head": {}, "tail": {}, "wc": {},
	"grep": {}, "egrep": {}, "fgrep": {}, "which": {}, "whoami": {}, "id": {}, "uname": {},
	"file": {}, "stat": {}, "du": {}, "df": {}, "cut": {}, "tr": {}, "basename": {}, "dirname": {},
	"realpath": {}, "readlink": {}, "true": {}, "false": {}, "test": {}, "[": {}, "cd": {}, "sleep": {},
	"diff": {}, "cmp": {}, "comm": {}, "nl": {}, "column": {}, "type": {},
	"ps": {}, "pgrep": {}, "lsof": {}, "jq": {},
	"printf": {forbiddenShort: "v"},
	"rg":     {forbidden: []string{"--pre", "--hostname-bin"}},
	"date":   {forbidden: []string{"--set"}, forbiddenShort: "s"},
	"sort":   {forbidden: []string{"--output", "--compress-program"}, forbiddenShort: "o"},
	"tree":   {forbidden: []string{"-o"}},
	"find":   {forbidden: []string{"-delete", "-fprint", "-fprint0", "-fprintf", "-fls"}},
}

var readOnlyGit = map[string]readOnlySpec{
	"status": {}, "rev-parse": {}, "ls-files": {}, "blame": {}, "shortlog": {}, "describe": {},
	"grep": {forbidden: []string{"--open-files-in-pager"}, forbiddenShort: "O"},
	"diff": {forbidden: []string{"--output", "--ext-diff"}},
	"log":  {forbidden: []string{"--output", "--ext-diff"}},
	"show": {forbidden: []string{"--output", "--ext-diff"}},
}

func (inv invocation) readOnly() bool {
	if inv.name != inv.base || inv.runtimeArgs {
		// A program outside the system directories, or one that gets
		// arguments the policy cannot check.
		return false
	}
	if inv.base == "git" {
		spec, ok := readOnlyGit[subcommand(inv.args)]
		return ok && spec.permits(inv.args[2:])
	}
	spec, ok := readOnlyPrograms[inv.base]
	return ok && spec.permits(inv.args[1:])
}

func (s readOnlySpec) permits(args []arg) bool {
	if len(s.forbidden) == 0 && s.forbiddenShort == "" {
		return true
	}
	for _, x := range args {
		if !x.literal {
			return false // an expansion could produce a forbidden option
		}
		for _, f := range s.forbidden {
			if matchesOption(x.value, f) {
				return false
			}
		}
		v := x.value
		if s.forbiddenShort != "" && len(v) > 1 && v[0] == '-' && v[1] != '-' && strings.ContainsAny(v[1:], s.forbiddenShort) {
			return false
		}
	}
	return true
}

// matchesOption reports whether word sets option. Long options also match
// "--name=value" and unambiguous prefixes such as "--out" for "--output".
func matchesOption(word, option string) bool {
	if word == option || strings.HasPrefix(word, option+"=") {
		return true
	}
	if !strings.HasPrefix(option, "--") || !strings.HasPrefix(word, "--") {
		return false
	}
	name, _, _ := strings.Cut(word, "=")
	return len(name) > 2 && strings.HasPrefix(option, name)
}
