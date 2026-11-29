package shell

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// Verdict is the policy outcome for a shell command.
type Verdict int

const (
	// VerdictAllow runs the command without asking.
	VerdictAllow Verdict = iota
	// VerdictAsk runs the command only after the user approves it.
	VerdictAsk
	// VerdictDeny never runs the command.
	VerdictDeny
)

// Rule matches a program invocation by its leading words, such as "git push".
// The first word matches the program name; a word without a slash also
// matches the same program run from a system directory like /usr/bin.
type Rule struct {
	Words []string
}

// ParseRule splits a rule such as "git status" into words.
func ParseRule(text string) (Rule, error) {
	words := strings.Fields(text)
	if len(words) == 0 {
		return Rule{}, fmt.Errorf("empty command rule")
	}
	return Rule{Words: words}, nil
}

// String returns the rule in its configuration form.
func (r Rule) String() string { return strings.Join(r.Words, " ") }

// Assessment explains a policy decision for one command string.
type Assessment struct {
	Verdict Verdict
	// Reasons lists why the command was denied or needs approval.
	Reasons []string
	// Rules are the rules that would cover every unapproved invocation when the
	// user approves them for the conversation. Empty when the command needs an
	// approval that cannot be remembered, such as a high-risk invocation.
	Rules []Rule
}

// Policy decides whether shell commands may run. Commands are parsed and every
// program invocation is checked, including pipeline stages, command lists,
// substitutions, wrapper commands such as sudo or xargs, and sh -c scripts.
type Policy struct {
	allow []Rule
	deny  []Rule
}

// NewPolicy builds a policy from configured allow and deny rules. Allowed
// invocations run without asking; denied invocations never run; read-only
// built-in commands run without asking; everything else needs approval.
// High-risk invocations such as recursive deletes always need approval.
func NewPolicy(allow, deny []string) (*Policy, error) {
	p := &Policy{}
	for _, text := range allow {
		r, err := ParseRule(text)
		if err != nil {
			return nil, fmt.Errorf("exec allow rule %q: %w", text, err)
		}
		p.allow = append(p.allow, r)
	}
	for _, text := range deny {
		r, err := ParseRule(text)
		if err != nil {
			return nil, fmt.Errorf("exec deny rule %q: %w", text, err)
		}
		p.deny = append(p.deny, r)
	}
	return p, nil
}

// Assess evaluates command. approved holds rules the user already allowed for
// the current conversation; they act like configured allow rules.
func (p *Policy) Assess(command string, approved []Rule) Assessment {
	a := &assessor{policy: p, approved: approved}
	a.script(command, false)
	switch {
	case len(a.denied) > 0:
		return Assessment{Verdict: VerdictDeny, Reasons: a.denied}
	case len(a.asks) == 0:
		return Assessment{Verdict: VerdictAllow}
	}
	out := Assessment{Verdict: VerdictAsk}
	remember := true
	for _, ask := range a.asks {
		if text := ask.text(command); !slices.Contains(out.Reasons, text) {
			out.Reasons = append(out.Reasons, text)
		}
		if ask.rule == nil {
			remember = false
		} else if !slices.ContainsFunc(out.Rules, func(r Rule) bool { return slices.Equal(r.Words, ask.rule.Words) }) {
			out.Rules = append(out.Rules, *ask.rule)
		}
	}
	if !remember {
		out.Rules = nil
	}
	return out
}

const maxScriptDepth = 8

type pendingAsk struct {
	reason string
	// subject is the invocation the reason is about; empty for the whole command.
	subject string
	rule    *Rule // nil when the approval cannot be remembered
}

type assessor struct {
	policy   *Policy
	approved []Rule
	denied   []string
	asks     []pendingAsk
	depth    int
}

func (a *assessor) ask(reason, subject string, rule *Rule) {
	a.asks = append(a.asks, pendingAsk{reason: reason, subject: subject, rule: rule})
}

// text names the subject only when it is part of a larger command.
func (p pendingAsk) text(command string) string {
	if p.subject == "" || p.subject == strings.TrimSpace(command) {
		return p.reason
	}
	return p.reason + ": " + p.subject
}

// callContext describes how a program invocation is started.
type callContext struct {
	// stdinPiped is set when standard input comes from a pipe or redirection.
	stdinPiped bool
	// runtimeArgs is set when a wrapper such as xargs or find -exec adds
	// arguments that are only known at run time.
	runtimeArgs bool
}

// script parses and checks a shell script, recursing for sh -c and eval.
// stdinPiped is set when the script itself reads a pipe or redirection.
func (a *assessor) script(src string, stdinPiped bool) {
	if a.depth >= maxScriptDepth {
		a.ask("Nests shell scripts too deeply to inspect", "", nil)
		return
	}
	a.depth++
	defer func() { a.depth-- }()

	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(src), "")
	if err != nil {
		a.ask("Could not be parsed: "+err.Error(), "", nil)
		return
	}
	// piped marks commands whose standard input comes from a pipe or redirection.
	piped := map[*syntax.CallExpr]bool{}
	if stdinPiped {
		markStdinReaders(file, piped)
	}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.BinaryCmd:
			if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
				markStdinReaders(n.Y, piped)
			}
		case *syntax.Stmt:
			for _, r := range n.Redirs {
				a.redirect(r)
				if feedsStdin(r.Op) {
					markStdinReaders(n, piped)
				}
			}
		case *syntax.CallExpr:
			a.call(n, piped[n])
		case *syntax.DeclClause:
			for _, assign := range n.Args {
				a.assignment(assign)
			}
		case *syntax.FuncDecl:
			a.ask("Defines a shell function", "", nil)
		case *syntax.CoprocClause:
			a.ask("Starts a coprocess", "", nil)
		}
		return true
	})
}

func feedsStdin(op syntax.RedirOperator) bool {
	switch op {
	case syntax.RdrIn, syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc:
		return true
	}
	return false
}

// markStdinReaders records every command inside node as reading the piped
// or redirected input. Commands in lists, blocks, loops, conditionals and
// substitutions all inherit that input, so the whole subtree is marked.
func markStdinReaders(node syntax.Node, piped map[*syntax.CallExpr]bool) {
	if node == nil {
		return
	}
	syntax.Walk(node, func(n syntax.Node) bool {
		if call, ok := n.(*syntax.CallExpr); ok {
			piped[call] = true
		}
		return true
	})
}

func (a *assessor) redirect(r *syntax.Redirect) {
	switch r.Op {
	case syntax.RdrOut, syntax.AppOut, syntax.ClbOut, syntax.RdrAll, syntax.AppAll, syntax.RdrInOut, syntax.DplOut:
	default:
		return
	}
	target, ok := wordLiteral(r.Word)
	if r.Op == syntax.DplOut && ok && (target == "-" || isDigits(target)) {
		return
	}
	switch target {
	case "/dev/null", "/dev/stdout", "/dev/stderr", "/dev/tty":
		if ok {
			return
		}
	}
	a.ask("Writes to a file", wordSource(r.Word), nil)
}

// assignment flags variables that change which program or code a shell runs.
func (a *assessor) assignment(assign *syntax.Assign) {
	if assign.Name != nil && hijacksExecution(assign.Name.Value) {
		a.ask("Changes "+assign.Name.Value+", which controls what programs run", "", nil)
	}
}

// hijacksExecution reports whether a variable can make a shell or a
// read-only program run other code. GIT_* covers variables such as
// GIT_EXTERNAL_DIFF, GIT_PAGER and GIT_CONFIG_*.
func hijacksExecution(name string) bool {
	switch name {
	case "PATH", "IFS", "BASH_ENV", "ENV", "PROMPT_COMMAND", "SHELLOPTS", "BASHOPTS", "PS4", "PAGER", "RIPGREP_CONFIG_PATH":
		return true
	}
	return strings.HasPrefix(name, "LD_") || strings.HasPrefix(name, "DYLD_") || strings.HasPrefix(name, "GIT_")
}

func (a *assessor) call(call *syntax.CallExpr, piped bool) {
	for _, assign := range call.Assigns {
		a.assignment(assign)
	}
	args := make([]arg, len(call.Args))
	for i, w := range call.Args {
		args[i] = newArg(w)
	}
	a.invocation(args, callContext{stdinPiped: piped})
}

// arg is one command word. Non-literal words keep their source text in value.
type arg struct {
	value   string
	literal bool
}

func newArg(w *syntax.Word) arg {
	if v, ok := wordLiteral(w); ok {
		return arg{value: v, literal: true}
	}
	return arg{value: wordSource(w)}
}

func literalArgs(values ...string) []arg {
	out := make([]arg, len(values))
	for i, v := range values {
		out[i] = arg{value: v, literal: true}
	}
	return out
}

// invocation checks one program run with its arguments.
func (a *assessor) invocation(args []arg, ctx callContext) {
	if len(args) == 0 {
		return
	}
	if !args[0].literal {
		a.ask("Program name is only known at run time", args[0].value, nil)
		return
	}
	inv := newInvocation(args)
	inv.runtimeArgs = ctx.runtimeArgs
	var possibleDeny *Rule
	for _, rule := range a.policy.deny {
		switch inv.matchDeny(rule) {
		case denyMatched:
			a.denied = append(a.denied, fmt.Sprintf("%q matches deny rule %q", inv.display(), rule.String()))
			return
		case denyPossible:
			possibleDeny = &rule
		}
	}
	if possibleDeny != nil {
		a.ask(fmt.Sprintf("May match deny rule %q once its arguments are known", possibleDeny.String()), inv.display(), nil)
		return
	}
	if handled := a.nested(inv, ctx); handled {
		return
	}
	if reason := highRisk(inv, ctx.stdinPiped); reason != "" {
		a.ask(reason, inv.display(), nil)
		return
	}
	if inv.unsafeOptions != "" {
		a.ask(inv.unsafeOptions, inv.display(), nil)
		return
	}
	if slices.ContainsFunc(a.policy.allow, inv.matchesAllow) || slices.ContainsFunc(a.approved, inv.matchesAllow) || inv.readOnly() {
		return
	}
	rule := inv.suggestedRule()
	a.ask("Not on the allow list", inv.display(), &rule)
}

// invocation is a program run normalized for matching.
type invocation struct {
	args []arg
	// name identifies the program for allow rules and the read-only list. It
	// is the base name for bare names and system directories, else the path.
	name string
	// base is the program's base name; deny rules and risk checks use it so a
	// path cannot hide a dangerous program.
	base string
	// unsafeOptions explains options that can run arbitrary code, if present.
	unsafeOptions string
	// runtimeArgs is set when a wrapper such as xargs adds more arguments at
	// run time.
	runtimeArgs bool
}

// hasRuntimeArgs reports whether any argument is only known at run time.
func (inv invocation) hasRuntimeArgs() bool {
	return inv.runtimeArgs || slices.ContainsFunc(inv.args[1:], func(x arg) bool { return !x.literal })
}

var systemDirs = []string{"/bin", "/usr/bin", "/usr/local/bin", "/sbin", "/usr/sbin", "/opt/homebrew/bin"}

func newInvocation(args []arg) invocation {
	program := args[0].value
	inv := invocation{base: path.Base(program), name: programName(program)}
	inv.args = append([]arg{{value: inv.base, literal: true}}, args[1:]...)
	if inv.base == "git" {
		inv.args, inv.unsafeOptions = normalizeGit(inv.args)
	}
	return inv
}

// normalizeGit drops global options that do not change what git runs, so
// "git -C dir push" matches "git push". Options that can make git run other
// programs are reported instead.
func normalizeGit(args []arg) ([]arg, string) {
	out := []arg{args[0]}
	i := 1
	for ; i < len(args); i++ {
		v := args[i].value
		switch {
		case !args[i].literal:
			return args, "Git option is only known at run time"
		case v == "-c" || strings.HasPrefix(v, "--config-env") || strings.HasPrefix(v, "--exec-path"):
			return args, "Git option can run other programs"
		case v == "-C" || v == "--git-dir" || v == "--work-tree" || v == "--namespace":
			i++
		case strings.HasPrefix(v, "--git-dir=") || strings.HasPrefix(v, "--work-tree=") || strings.HasPrefix(v, "--namespace="),
			v == "--no-pager" || v == "-P" || v == "-p" || v == "--paginate" || v == "--bare" || v == "--no-replace-objects" || v == "--literal-pathspecs":
		case strings.HasPrefix(v, "-"):
			return args, "Git option is not recognized"
		default:
			return append(out, args[i:]...), ""
		}
	}
	return out, ""
}

// programName treats programs in system directories like bare names.
func programName(program string) string {
	if !strings.Contains(program, "/") || slices.Contains(systemDirs, path.Dir(program)) {
		return path.Base(program)
	}
	return program
}

func (inv invocation) display() string {
	values := make([]string, len(inv.args))
	for i, a := range inv.args {
		values[i] = a.value
	}
	values[0] = inv.name
	return strings.Join(values, " ")
}

func (inv invocation) programMatches(word string) bool {
	return inv.name == programName(word)
}

// matchesAllow requires the rule words to be the invocation's leading words.
func (inv invocation) matchesAllow(rule Rule) bool {
	if len(rule.Words) > len(inv.args) || !inv.programMatches(rule.Words[0]) {
		return false
	}
	for i, w := range rule.Words[1:] {
		a := inv.args[i+1]
		if !a.literal || a.value != w {
			return false
		}
	}
	return true
}

type denyResult int

const (
	denyNone denyResult = iota
	denyMatched
	// denyPossible means a word only known at run time may be the subcommand.
	denyPossible
)

// matchDeny matches the program by base name. The second rule word must be
// the subcommand: the first non-option word, or a later one while every word
// before it may be an option value, so "kubectl -n prod delete" still matches
// "kubectl delete" but "git commit -m push" does not match "git push". The
// remaining rule words match anywhere after the subcommand, in order. A rule
// whose second word is an option matches its words anywhere, in order.
func (inv invocation) matchDeny(rule Rule) denyResult {
	if path.Base(rule.Words[0]) != inv.base {
		return denyNone
	}
	if len(rule.Words) == 1 {
		return denyMatched
	}
	args := inv.args
	if strings.HasPrefix(rule.Words[1], "-") {
		// A rule such as "rm -rf /" names options, not a subcommand.
		return matchWordsInOrder(args[1:], rule.Words[1:])
	}
	sub := 0
	for i := 1; i < len(args) && sub == 0; i++ {
		x := args[i]
		switch {
		case x.literal && strings.HasPrefix(x.value, "-"):
			continue
		case x.literal && x.value == rule.Words[1]:
			sub = i
		case !takesValue(args[i-1]):
			if !x.literal {
				return denyPossible
			}
			return denyNone
		}
	}
	if sub == 0 {
		return denyNone
	}
	return matchWordsInOrder(args[sub+1:], rule.Words[2:])
}

// matchWordsInOrder reports a match when every word appears among args in
// order, so other options placed between them cannot avoid the rule.
func matchWordsInOrder(args []arg, words []string) denyResult {
	for _, a := range args {
		if len(words) == 0 {
			break
		}
		if a.literal && a.value == words[0] {
			words = words[1:]
		}
	}
	if len(words) == 0 {
		return denyMatched
	}
	return denyNone
}

// takesValue reports whether x is an option that may consume the next word.
func takesValue(x arg) bool {
	return x.literal && strings.HasPrefix(x.value, "-") && x.value != "--" && !strings.Contains(x.value, "=")
}

// subcommandPrograms get a two-word suggested rule such as "git push".
var subcommandPrograms = map[string]bool{
	"git": true, "go": true, "npm": true, "pnpm": true, "yarn": true, "bun": true, "deno": true,
	"cargo": true, "docker": true, "podman": true, "kubectl": true, "helm": true, "brew": true,
	"pip": true, "pip3": true, "uv": true, "poetry": true, "gh": true, "terraform": true,
	"systemctl": true, "launchctl": true, "apt": true, "apt-get": true, "make": true,
}

func (inv invocation) suggestedRule() Rule {
	words := []string{inv.name}
	if subcommandPrograms[inv.base] && len(inv.args) > 1 {
		if sub := inv.args[1]; sub.literal && sub.value != "" && !strings.HasPrefix(sub.value, "-") {
			words = append(words, sub.value)
		}
	}
	return Rule{Words: words}
}

func wordLiteral(w *syntax.Word) (string, bool) {
	if w == nil {
		return "", false
	}
	var b strings.Builder
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			b.WriteString(unescapeUnquoted(p.Value))
		case *syntax.SglQuoted:
			if p.Dollar {
				return "", false
			}
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			if p.Dollar {
				return "", false
			}
			for _, inner := range p.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return "", false
				}
				b.WriteString(unescapeDoubleQuoted(lit.Value))
			}
		default:
			return "", false
		}
	}
	return b.String(), true
}

func unescapeUnquoted(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			if s[i] == '\n' {
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func unescapeDoubleQuoted(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("$`\"\\\n", s[i+1]) >= 0 {
			i++
			if s[i] == '\n' {
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func wordSource(w *syntax.Word) string {
	if w == nil {
		return ""
	}
	var b strings.Builder
	if err := syntax.NewPrinter().Print(&b, w); err != nil {
		return "?"
	}
	return b.String()
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
