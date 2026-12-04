package onboard

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/DataDog/ddtest/internal/testcommand"
	"github.com/kballard/go-shellquote"
	"mvdan.cc/sh/v3/syntax"
)

// Ruby tasks can execute arbitrary code. Replay only a single explicit entry
// point; retain ambiguous shell setup for review instead of guessing its scope.
func resolveRubyStep(root string, workflow ciWorkflow, job runtimeJob, step runtimeStep, framework string) commandResolution {
	if step.ResolutionError != "" {
		return unresolvedCommand(step.ResolutionError)
	}
	if strings.TrimSpace(step.Run) == "" {
		return commandResolution{}
	}
	directory := filepath.Clean(stepDirectory(workflow, job, step))
	if !filepath.IsLocal(directory) || strings.ContainsAny(directory, "$`~") {
		return unresolvedCommand("Ruby working-directory needs explicit review: " + directory)
	}
	if rubyMaintenanceStep(step.Run) {
		return commandResolution{Review: true, Reason: "Documentation, lint or release tooling is maintenance, outside " + framework + " test scope."}
	}
	if resolution, ok := rubyDatabaseSetup(root, directory, step.Run, framework); ok {
		return resolution
	}
	if resolution, handled := resolveRubyStepWithSetup(root, workflow, job, step, framework); handled {
		return resolution
	}
	parts, parseErr := staticCommands(step.Run)
	matched := testcommand.Matches(filepath.Join(root, directory), step.Run, "ruby", framework)
	if parseErr == nil && len(parts) == 1 {
		words := parts[0]
		if len(words) > 2 && filepath.Base(words[0]) == "bundle" && words[1] == "exec" {
			words = words[2:]
		}
		if len(words) > 0 {
			name := filepath.Base(words[0])
			if name == "rspec" && framework != "rspec" || name == "rails" && framework != "minitest" {
				return commandResolution{Review: true, Reason: "Explicit command belongs to the other Ruby framework; validate it separately."}
			}
			if name == "ruby" && framework == "minitest" {
				for _, word := range words[1:] {
					matched = matched || strings.Contains(word, "_test.rb") || strings.Contains(word, "minitest")
				}
			}
		}
		if len(words) > 0 && filepath.Base(words[0]) == "rake" {
			if !testcommand.Matches(filepath.Join(root, directory), step.Run, "ruby", framework) {
				return commandResolution{Review: true, Reason: "Ruby maintenance task is outside test validation."}
			}
			if resolution, done := resolveRubyRakeTargets(root, directory, step.Run, parts[0], words, framework); done {
				for i := range resolution.Tests {
					resolution.Tests[i].StepScopeNotes = append(resolution.Tests[i].StepScopeNotes, outputPipeNotes(step.Run, resolution.Tests[i].Command)...)
				}
				return resolution
			}
		}
	}
	if !matched {
		if strings.Contains(step.Run, "test") || strings.Contains(step.Run, "spec") {
			if parseErr == nil && rubyOutsideUninstrumentedJob(root, workflow, job, parts, framework) {
				return commandResolution{Review: true, Code: CodeUninstrumentedJob, Reason: "Uninstrumented CI job with no recognized " + framework + " step: this command is outside validation and its tests, if any, are not reported to Datadog. If it runs " + framework + " tests, add the Datadog action to this job and rerun validation: " + step.Run}
			}
			return unresolvedCommand("Ruby test wrapper was not resolved; ddtest cannot tell which tests it runs: " + step.Run)
		}
		// An expression such as bundle exec ${{ matrix.command }} may select the
		// tests, so it stays in the required scope.
		if workflowExpression.MatchString(step.Run) {
			return unresolvedCommand("Ruby command expression was not resolved; ddtest cannot tell which tests it runs: " + step.Run)
		}
		// Dynamic shell syntax hides what a repository script runs or which
		// bundle and Ruby options later steps inherit, so keep it visible.
		if parseErr != nil && (strings.Contains(step.Run, "./") || strings.HasPrefix(strings.TrimSpace(step.Run), "bin/") || strings.Contains(step.Run, "BUNDLE_GEMFILE") || strings.Contains(step.Run, "RUBYOPT") || strings.Contains(step.Run, "bundle exec")) {
			return unresolvedCommand("Repository script or Ruby setup could not be resolved statically; ddtest cannot tell which tests it runs: " + step.Run)
		}
		if parseErr == nil && slices.ContainsFunc(parts, rubyRepositoryScript) {
			return unresolvedCommand("Repository script may run " + framework + " tests; ddtest cannot tell which ones: " + step.Run)
		}
		if strings.Contains(step.Run, "bundle exec") || strings.Contains(step.Run, "bin/") {
			return commandResolution{Review: true, Reason: "Ruby task or wrapper was not identified as " + framework + "; inspect it separately if it runs tests."}
		}
		return commandResolution{}
	}
	parts, err := staticCommands(step.Run)
	if err != nil || len(parts) != 1 || len(parts[0]) == 0 || strings.Contains(parts[0][0], "=") {
		return unresolvedCommand("Ruby test entry point requires a single explicit command; ddtest cannot replay its shell setup: " + step.Run)
	}
	command := shellquote.Join(parts[0]...)
	return commandResolution{Matched: true, Tests: []TestCommand{{Directory: directory, Command: command, StepScopeNotes: outputPipeNotes(step.Run, command)}}}
}

// rubyArtifactCommands only create directories, move or copy files, or
// print: after the tests they handle reports, not the tests.
var rubyArtifactCommands = []string{"mkdir", "mv", "cp", "echo", "printf", "true"}

// resolveRubyStepWithSetup resolves a step made of literal exports, exactly
// one test command and then commands that only handle its artifacts, as in
// export CC_TEST_REPORTER_ID=...; bundle exec rake; mv coverage/... tmp/.
// The exports become the configuration's environment. A rake
// RUBYOPT="$RUBYOPT <options>" argument extends the preload for the tests
// rake runs: locally the options join the configuration's RUBYOPT, which
// validation extends with its own preload. It handles only steps with more
// than one statement or such an argument; anything else it can't follow
// (control flow, computed values, several test commands) stays unresolved.
func resolveRubyStepWithSetup(root string, workflow ciWorkflow, job runtimeJob, step runtimeStep, framework string) (commandResolution, bool) {
	file, ok := parseCIShell(step.Run)
	if !ok || len(file.Stmts) == 0 {
		return commandResolution{}, false
	}
	// Commands joined by && run in order, like separate lines; only a test
	// and the tools rubyOutsideTool accepts may be joined so.
	statements, chained := rubySequence(file.Stmts)
	if len(statements) == 1 {
		// One statement is the single-command rules' unless it extends RUBYOPT.
		call, isCall := statements[0].Cmd.(*syntax.CallExpr)
		if !isCall || !slices.ContainsFunc(call.Args, func(word *syntax.Word) bool { _, ok := rubyExtendedOptions(word); return ok }) {
			return commandResolution{}, false
		}
	}
	unresolved := unresolvedCommand("Ruby test entry point requires a single explicit command; ddtest cannot replay its shell setup: " + step.Run)
	env := map[string]string{}
	test := -1
	var command string
	var notes []string
	extended := false
	for i, stmt := range statements {
		if stmt.Background || stmt.Coprocess || stmt.Negated || len(stmt.Redirs) > 0 {
			return unresolved, len(file.Stmts) > 1
		}
		if _, call := stmt.Cmd.(*syntax.CallExpr); chained[i] && !call {
			return unresolved, true
		}
		switch cmd := stmt.Cmd.(type) {
		case *syntax.DeclClause:
			assigns, ok := declarationAssignments(cmd)
			if test >= 0 || !ok || cmd.Variant.Value != "export" {
				return unresolved, len(file.Stmts) > 1
			}
			for _, assign := range assigns {
				value, literal := rubyLiteralWord(assign.Value)
				// An append needs the inherited value; RUBYOPT and Datadog
				// settings would change the instrumentation unseen.
				if assign.Name == nil || assign.Naked || assign.Append || assign.Index != nil || assign.Array != nil || !literal || assign.Name.Value == "RUBYOPT" || strings.HasPrefix(assign.Name.Value, "DD_") {
					return unresolved, true
				}
				env[assign.Name.Value] = value
			}
		case *syntax.CallExpr:
			if len(cmd.Args) == 0 || len(cmd.Assigns) > 0 {
				return unresolved, len(file.Stmts) > 1
			}
			name, _ := rubyLiteralWord(cmd.Args[0])
			// A lint, audit or release tool can't start the tests, and it
			// leaves the sources they run as they are.
			if tool, ok := rubyOutsideTool(cmd); ok {
				position := "before"
				if test >= 0 {
					position = "after"
				}
				notes = append(notes, "This CI step also runs "+tool+" "+position+" its "+framework+" tests; it can't start "+framework+" and is outside this validation.")
				continue
			}
			if chained[i] && test >= 0 {
				return unresolved, true
			}
			if test >= 0 && slices.Contains(rubyArtifactCommands, name) {
				for _, word := range cmd.Args[1:] {
					text, literal := rubyLiteralWord(word)
					// Only report paths: copying other files may prepare a
					// later test step.
					if !literal || name != "echo" && name != "printf" && !strings.HasPrefix(text, "-") && !rubyReportPath(text) {
						return unresolved, true
					}
				}
				continue
			}
			if test >= 0 {
				return unresolved, len(file.Stmts) > 1
			}
			var words []string
			extends := false
			for j, word := range cmd.Args {
				if j > 0 {
					if options, ok := rubyExtendedOptions(word); ok {
						env["RUBYOPT"], extends = options, true
						continue
					}
				}
				words = append(words, shellText(word))
			}
			// Only a recognized test command ends the setup; any other command
			// before it is left to the single-command rules.
			single := step
			single.Run = strings.Join(words, " ")
			if candidate := resolveRubyStep(root, workflow, job, single, framework); !candidate.Matched {
				return commandResolution{}, false
			}
			test, command, extended = i, single.Run, extends
		default:
			return unresolved, len(file.Stmts) > 1
		}
	}
	if test < 0 || len(statements) == 1 && !extended {
		return commandResolution{}, false
	}
	single := step
	single.Run = command
	resolution := resolveRubyStep(root, workflow, job, single, framework)
	if !resolution.Matched || resolution.Reason != "" || len(resolution.Tests) != 1 {
		return unresolved, true
	}
	if extra, ok := env["RUBYOPT"]; ok && extended {
		// The argument extends the RUBYOPT the step inherits: keep the
		// options it already carries (validation owns the preload).
		inherited := ""
		for _, layer := range []map[string]string{workflow.Env, job.Env, step.Env} {
			if value, set := layer["RUBYOPT"]; set {
				inherited = value
			}
		}
		inherited = strings.Replace(inherited, rubyInstallerPreload, "", 1)
		inherited = strings.NewReplacer("${{ env.RUBYOPT }}", "", "${{env.RUBYOPT}}", "").Replace(inherited)
		env["RUBYOPT"] = strings.Join(strings.Fields(inherited+" "+extra), " ")
	}
	resolution.Tests[0].Environment = mergeEnvironment(resolution.Tests[0].Environment, env)
	resolution.Tests[0].StepScopeNotes = append(resolution.Tests[0].StepScopeNotes, notes...)
	if len(notes) > 0 {
		resolution.ReviewReason = joinDiagnostic(resolution.ReviewReason, strings.Join(notes, " "))
	}
	return resolution, true
}

// rubySequence flattens statements joined by && into the commands they run in
// order, reporting which ones came from such a chain. Any other operator
// stays one statement, which the caller rejects.
func rubySequence(statements []*syntax.Stmt) ([]*syntax.Stmt, []bool) {
	var flat []*syntax.Stmt
	var chained []bool
	for _, stmt := range statements {
		if binary, ok := stmt.Cmd.(*syntax.BinaryCmd); ok && binary.Op == syntax.AndStmt && !stmt.Background && !stmt.Coprocess && !stmt.Negated && len(stmt.Redirs) == 0 {
			inner, _ := rubySequence([]*syntax.Stmt{binary.X, binary.Y})
			flat = append(flat, inner...)
			for range inner {
				chained = append(chained, true)
			}
			continue
		}
		flat, chained = append(flat, stmt), append(chained, false)
	}
	return flat, chained
}

// rubyAutocorrectCluster matches short options combined with -a, -A or -x.
var rubyAutocorrectCluster = regexp.MustCompile(`^-[a-zA-Z]*[aAx][a-zA-Z]*$`)

// Options that make a Ruby lint or format tool rewrite sources.
var rubyAutocorrectOptions = []string{"-a", "-A", "-x", "--autocorrect", "--autocorrect-all", "--auto-correct", "--auto-correct-all", "--fix", "--fix-layout", "--write", "-w", "--fix-unsafely"}

// rubyOutsideTool reports a command, as in bundle exec rubocop --parallel,
// that runs a Ruby lint, audit, documentation or gem release tool, which can't
// start tests, without autocorrection: tests before or after it in the job
// run the same code.
func rubyOutsideTool(call *syntax.CallExpr) (string, bool) {
	if len(call.Assigns) > 0 {
		return "", false
	}
	var words []string
	for _, word := range call.Args {
		text, literal := rubyLiteralWord(word)
		if !literal {
			return "", false
		}
		words = append(words, text)
	}
	tool := words
	if len(tool) > 2 && tool[0] == "bundle" && tool[1] == "exec" {
		tool = tool[2:]
	}
	if len(tool) == 0 || strings.ContainsAny(tool[0], "$=") {
		return "", false
	}
	name := strings.TrimPrefix(tool[0], "bin/")
	switch {
	case slices.Contains(rubyMaintenanceTools, name) && strings.Count(tool[0], "/") <= 1:
		if slices.ContainsFunc(tool[1:], func(arg string) bool {
			option, _, _ := strings.Cut(arg, "=")
			return slices.Contains(rubyAutocorrectOptions, option) || rubyAutocorrectCluster.MatchString(arg)
		}) {
			return "", false
		}
	case len(tool) > 1 && slices.Contains(rubyReleaseSubcommands[name], tool[1]) && tool[1] != "build":
	default:
		return "", false
	}
	return strings.Join(words, " "), true
}

// rubyReportPaths are directories that only hold test reports and coverage.
var rubyReportPaths = []string{"coverage", "report", "reports", "test-results", "test_results", "tmp", "artifacts", "log", "logs", "junit"}

// rubyReportPath reports a path under a report or coverage directory.
func rubyReportPath(path string) bool {
	path = strings.TrimPrefix(path, "./")
	if strings.HasPrefix(path, "/tmp/") {
		return true
	}
	first, _, _ := strings.Cut(path, "/")
	return slices.Contains(rubyReportPaths, strings.TrimSuffix(first, "/"))
}

// rubyLiteralWord is a shell word's text when it expands nothing, with its
// escapes decoded as the shell decodes them.
func rubyLiteralWord(word *syntax.Word) (string, bool) {
	if word == nil {
		return "", true
	}
	var text strings.Builder
	for _, part := range word.Parts {
		switch part := part.(type) {
		case *syntax.Lit:
			text.WriteString(rubyUnescape(part.Value, false))
		case *syntax.SglQuoted:
			text.WriteString(part.Value)
		case *syntax.DblQuoted:
			for _, inner := range part.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return "", false
				}
				text.WriteString(rubyUnescape(lit.Value, true))
			}
		default:
			return "", false
		}
	}
	return text.String(), true
}

// rubyUnescape decodes backslash escapes: unquoted, a backslash quotes the
// next character; inside double quotes, only before $, `, " and \.
func rubyUnescape(value string, quoted bool) string {
	var text strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i+1 < len(value) && (!quoted || strings.IndexByte("$`\"\\", value[i+1]) >= 0) {
			i++
		}
		text.WriteByte(value[i])
	}
	return text.String()
}

// rubyExtendedOptions reads a RUBYOPT="$RUBYOPT <literal options>" argument
// and returns the options it adds.
func rubyExtendedOptions(word *syntax.Word) (string, bool) {
	if len(word.Parts) != 2 {
		return "", false
	}
	prefix, ok := word.Parts[0].(*syntax.Lit)
	quoted, isQuoted := word.Parts[1].(*syntax.DblQuoted)
	if !ok || prefix.Value != "RUBYOPT=" || !isQuoted || len(quoted.Parts) != 2 {
		return "", false
	}
	read, isRead := quoted.Parts[0].(*syntax.ParamExp)
	rest, isLit := quoted.Parts[1].(*syntax.Lit)
	if !isRead || !isLit || read.Param.Value != "RUBYOPT" || read.Exp != nil || read.Index != nil || read.Slice != nil || read.Repl != nil || read.Length || read.Excl || !strings.HasPrefix(rest.Value, " ") {
		return "", false
	}
	return strings.TrimSpace(rest.Value), true
}

// rubyMaintenanceTools generate documentation, lint or release a gem; they
// never run tests.
var rubyMaintenanceTools = []string{"rdoc", "ri", "yard", "yardoc", "rubocop", "standardrb", "rufo", "reek", "brakeman", "bundle-audit", "bundler-audit", "erb_lint", "erblint"}

// rubyReleaseSubcommands build or publish a gem.
var rubyReleaseSubcommands = map[string][]string{"gem": {"build", "push", "yank", "owner", "signin", "cert"}}

// rubyDependencySubcommands only install or inspect gems around maintenance.
// Alone they are ordinary setup, not maintenance.
var rubyDependencySubcommands = map[string][]string{
	"gem":    {"install", "unpack", "fetch", "uninstall", "update", "list", "specification"},
	"bundle": {"install", "config", "update", "lock", "package", "cache", "check", "binstubs", "clean", "outdated"},
}

// rubyShellBuiltins only move, print or inspect files around maintenance.
var rubyShellBuiltins = []string{"cd", "cp", "mv", "mkdir", "rm", "ln", "echo", "printf", "cat", "ls", "touch", "tar", "pwd", "true"}

// rubyMaintenanceStep reports whether every command of a step is
// documentation, lint or release tooling, or file handling around it, with at
// least one such tool. It never runs Rake, Ruby, a test runner or a
// repository script, so it is maintenance, not test scope.
func rubyMaintenanceStep(run string) bool {
	file, err := syntax.NewParser().Parse(strings.NewReader(run), "")
	if err != nil {
		return false
	}
	tools := 0
	// Only plain commands joined by newlines, ";" or "&&" are classified.
	// Background jobs, pipes, "||", subshells, groups, redirections and
	// substitutions can hide or start another command, as in
	// "rubocop & rspec spec/integration".
	var visit func(stmt *syntax.Stmt) bool
	visit = func(stmt *syntax.Stmt) bool {
		if stmt.Background || stmt.Coprocess || stmt.Negated || len(stmt.Redirs) > 0 {
			return false
		}
		switch command := stmt.Cmd.(type) {
		case *syntax.BinaryCmd:
			return command.Op == syntax.AndStmt && visit(command.X) && visit(command.Y)
		case *syntax.CallExpr:
			if len(command.Assigns) > 0 || len(command.Args) == 0 {
				return false
			}
			var words []string
			for _, word := range command.Args {
				text, static := rubyStaticWord(word)
				if !static {
					return false
				}
				words = append(words, text)
			}
			if len(words) > 2 && words[0] == "bundle" && words[1] == "exec" {
				words = words[2:]
			}
			if strings.ContainsAny(words[0], "$=/") {
				return false
			}
			switch {
			case slices.Contains(rubyMaintenanceTools, words[0]):
				tools++
			case len(words) > 1 && slices.Contains(rubyReleaseSubcommands[words[0]], words[1]):
				tools++
			case len(words) > 1 && slices.Contains(rubyDependencySubcommands[words[0]], words[1]):
			case slices.Contains(rubyShellBuiltins, words[0]):
			default:
				return false
			}
			return true
		}
		return false
	}
	for _, stmt := range file.Stmts {
		if !visit(stmt) {
			return false
		}
	}
	return tools > 0
}

// rubyStaticWord returns a word made only of literal and quoted literal text.
func rubyStaticWord(word *syntax.Word) (string, bool) {
	var text strings.Builder
	for _, part := range word.Parts {
		switch part := part.(type) {
		case *syntax.Lit:
			text.WriteString(part.Value)
		case *syntax.SglQuoted:
			text.WriteString(part.Value)
		case *syntax.DblQuoted:
			for _, inner := range part.Parts {
				literal, ok := inner.(*syntax.Lit)
				if !ok {
					return "", false
				}
				text.WriteString(literal.Value)
			}
		default:
			return "", false
		}
	}
	return text.String(), true
}

// rubyOutsideUninstrumentedJob reports whether a command that only mentions
// tests, with no framework, Rake, Ruby or repository entry point, runs in a
// CI job that has no Datadog action and no step recognized as framework's.
// Such a job was not set up for the framework, so its command is reported as
// outside validation instead of blocking it. Repository scripts, Rake and
// expressions stay in scope: they may well run the framework.
func rubyOutsideUninstrumentedJob(root string, workflow ciWorkflow, job runtimeJob, parts [][]string, framework string) bool {
	if len(job.Steps) == 0 || slices.ContainsFunc(parts, rubyRepositoryScript) {
		return false
	}
	for _, words := range parts {
		if len(words) > 2 && filepath.Base(words[0]) == "bundle" && words[1] == "exec" {
			words = words[2:]
		}
		if len(words) == 0 || slices.Contains([]string{"rake", "ruby", "rspec", "rails", "minitest", "m", "testrb"}, filepath.Base(words[0])) || strings.ContainsAny(words[0], "$/") {
			return false
		}
	}
	// Siblings resolve without job context, so this check cannot recurse.
	sibling := job
	sibling.Steps = nil
	for _, step := range job.Steps {
		if _, ok := datadogSetup(step); ok {
			return false
		}
		if step.Run != "" && resolveRubyStep(root, workflow, sibling, step, framework).Matched {
			return false
		}
	}
	return true
}

// rubyMaintenanceBinstubs are repository binstubs that never run tests.
var rubyMaintenanceBinstubs = []string{"rubocop", "standardrb", "brakeman", "bundle-audit", "bundler-audit", "erb_lint", "erblint", "setup", "dev", "yarn", "webpack", "importmap"}

// A repository script such as ./ci/run, bin/ci or ruby ci/run.rb may wrap the
// tests, so it stays in the required scope instead of disappearing from it.
func rubyRepositoryScript(words []string) bool {
	if len(words) > 2 && filepath.Base(words[0]) == "bundle" && words[1] == "exec" {
		words = words[2:]
	}
	// An interpreter's script argument is a repository file even without a
	// directory, as in bash ci.sh.
	interpreter := len(words) > 1 && slices.Contains([]string{"sh", "bash", "ruby"}, words[0]) && !strings.HasPrefix(words[1], "-")
	if interpreter {
		words = words[1:]
	}
	if len(words) == 0 || !interpreter && !strings.Contains(words[0], "/") || filepath.IsAbs(words[0]) || strings.HasPrefix(words[0], "~") {
		return false
	}
	return !slices.Contains(rubyMaintenanceBinstubs, strings.TrimSuffix(filepath.Base(words[0]), ".rb"))
}

// resolveRubyRakeTargets resolves the Rake targets one step runs: its explicit
// targets, or for a bare rake the Rakefile's literal default task. done is
// false when the step is an ordinary test command for the caller to resolve.
//
// When the targets include the framework's own task (spec for RSpec, test for
// Minitest) next to other targets, local validation runs only the framework's
// task, bound to this CI step, and the other targets are reported: they run in
// the same instrumented step without being validated.
func resolveRubyRakeTargets(root, directory, run string, command, words []string, framework string) (commandResolution, bool) {
	task, other := "spec", "test"
	if framework == "minitest" {
		task, other = "test", "spec"
	}
	targets, flags, rakefile := rubyRakeArguments(words[1:])
	explicit := len(targets) > 0
	if !explicit && (rakefile == "" || rakefile == "Rakefile") {
		targets = rubyDefaultTargets(root, directory)
	}
	ownTask := func(word string) bool { return word == task || strings.HasPrefix(word, task+":") }
	otherTask := func(word string) bool { return word == other || strings.HasPrefix(word, other+":") }
	own := slices.DeleteFunc(slices.Clone(targets), func(word string) bool { return !ownTask(word) })
	if len(own) == 0 {
		if slices.ContainsFunc(targets, otherTask) {
			return commandResolution{Review: true, Reason: "Rake " + other + " task belongs to the other Ruby framework; validate it separately."}, true
		}
		if !explicit {
			return unresolvedCommand("Rake default task could not be read statically or does not name the " + task + " task; ddtest cannot tell which " + framework + " tests this step runs."), true
		}
		return unresolvedCommand("Custom Rake task does not name the " + task + " task; ddtest cannot tell which " + framework + " tests this step runs."), true
	}
	others := slices.DeleteFunc(slices.Clone(targets), ownTask)
	if len(others) == 0 {
		// The step runs only the framework's tasks; execute it unchanged.
		return commandResolution{}, false
	}
	// Keep options unresolved instead of guessing how they affect a narrower
	// invocation.
	if flags {
		return unresolvedCommand("Rake invocation combines the " + task + " task and other targets with options ddtest cannot separate: " + shellquote.Join(words...)), true
	}
	selected := append(slices.Clone(command[:len(command)-len(words)+1]), own...)
	otherFramework := ""
	if slices.ContainsFunc(others, otherTask) {
		otherFramework = " (including the other Ruby framework's " + other + " task)"
	}
	note := "This CI step also runs Rake task(s) " + strings.Join(others, ", ") + otherFramework + " in the same process. Local validation covers only " + shellquote.Join(selected...) + "; instrumenting this step also reports those tasks' tests to Datadog, and they are not validated. Report this to the user; running " + framework + " in its own step keeps the other tasks uninstrumented."
	return commandResolution{Matched: true, ReviewReason: note, Tests: []TestCommand{{Directory: directory, Command: shellquote.Join(selected...), StepScopeNotes: []string{note}}}}, true
}

// rubyRakeOperandOptions take the next word as their value, which is never a
// task: rake -f Rakefile spec runs only spec.
var rubyRakeOperandOptions = []string{"-f", "--rakefile", "-I", "--libdir", "-r", "--require", "-R", "--rakelibdir", "-e", "--execute", "-p", "--execute-print", "-E", "--execute-continue"}

// rubyRakeArguments separates Rake's task targets from its options, their
// values and VAR=value arguments, which apply to the whole invocation. It
// also returns the selected Rakefile, when one is named.
func rubyRakeArguments(arguments []string) (targets []string, flags bool, rakefile string) {
	for i := 0; i < len(arguments); i++ {
		word := arguments[i]
		switch {
		case slices.Contains(rubyRakeOperandOptions, word):
			flags = true
			if i+1 < len(arguments) {
				i++
				if word == "-f" || word == "--rakefile" {
					rakefile = arguments[i]
				}
			}
		case strings.HasPrefix(word, "--rakefile="):
			flags, rakefile = true, strings.TrimPrefix(word, "--rakefile=")
		case (word == "-j" || word == "--jobs") && i+1 < len(arguments) && strings.Trim(arguments[i+1], "0123456789") == "":
			flags = true
			i++
		case strings.HasPrefix(word, "-") || strings.Contains(word, "="):
			flags = true
		default:
			targets = append(targets, word)
		}
	}
	return targets, flags, rakefile
}

// rubyDefaultTarget is one literal default task declaration, such as
// task default: :spec, task :default => [:spec, :features] or
// task default: %w[spec features].
var rubyDefaultTarget = regexp.MustCompile(`^task\s+(?::default\s*=>|default:)\s*(.+?)\s*(?:#.*)?$`)

// rubyDefaultTargetList is a literal list of symbols or strings.
var rubyDefaultTargetName = regexp.MustCompile(`^(?::|"|')?([A-Za-z_][A-Za-z0-9_:]*)(?:"|')?$`)

// rubyDefaultTargets reads the Rakefile's literal default task without loading
// Ruby code. Several or computed declarations, or enhancements, are unknown
// (nil). Execution of a single-framework default keeps the bare rake command.
func rubyDefaultTargets(root, directory string) []string {
	path := filepath.Join(root, directory, "Rakefile")
	info, valid := repositoryFile(root, filepath.Dir(path), "Rakefile")
	if !valid || info.Size() > 256*1024 {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var targets []string
	found := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || !strings.Contains(line, "default") {
			continue
		}
		match := rubyDefaultTarget.FindStringSubmatch(line)
		if found || match == nil {
			return nil
		}
		found = true
		value := match[1]
		switch {
		case strings.HasPrefix(value, "%w[") || strings.HasPrefix(value, "%i["):
			if !strings.HasSuffix(value, "]") {
				return nil
			}
			value = strings.Join(strings.Fields(value[3:len(value)-1]), ",")
		case strings.HasPrefix(value, "["):
			if !strings.HasSuffix(value, "]") {
				return nil
			}
			value = value[1 : len(value)-1]
		}
		for _, item := range strings.Split(value, ",") {
			name := rubyDefaultTargetName.FindStringSubmatch(strings.TrimSpace(item))
			if name == nil {
				return nil
			}
			targets = append(targets, name[1])
		}
	}
	if len(targets) == 0 {
		return nil
	}
	return targets
}

// RubyValidationCommand retains the CI entry point when there is one choice.
func RubyValidationCommand(root, framework, override string) (string, error) {
	if strings.TrimSpace(override) != "" {
		return override, nil
	}
	scope, err := DiscoverValidationScope(root, framework)
	if err != nil {
		return "", err
	}
	if len(scope.Commands) > 1 {
		return "", fmt.Errorf("multiple %s CI configurations found; inspect --all --check-only or select one with --command", framework)
	}
	if len(scope.Commands) == 1 {
		entry := scope.Commands[0]
		if entry.Directory != "." || len(entry.Environment) > 0 || len(entry.UnvalidatedSetup) > 0 {
			return "", fmt.Errorf("ruby CI command requires its working-directory/environment/setup; use --all or validate an explicit --command from that prepared environment")
		}
		return entry.Command, nil
	}
	return "", nil
}

// rubyJobActive evaluates whether a job runs on a matrix row, as the Ruby
// runtime check does.
func rubyJobActive(job runtimeJob, row map[string]any) (bool, error) {
	return possibleJobCondition(job.If, row)
}

// rubyStepActive evaluates whether a step runs on a matrix row, as the Ruby
// runtime check does.
func rubyStepActive(workflow ciWorkflow, job runtimeJob, step runtimeStep, row map[string]any) (bool, error) {
	return stepCondition(step, row, conditionEnvironment(workflow, job, step, row))
}

// RubyCIConfiguration inventories static Ruby selections. The caller checks
// requirements with RubyGems itself, against the actual installed bundle.
func RubyCIConfiguration(root, framework string) RuntimeCheck {
	return RubyCIConfigurationForSite(root, framework, "")
}

// RubyCIConfigurationForSite is RubyCIConfiguration that also requires each
// instrumented entry's Datadog action to report to the selected site (empty:
// any site). An incomplete action keeps its entry inconclusive.
func RubyCIConfigurationForSite(root, framework, site string) RuntimeCheck {
	return RubyCIConfigurationFrom(root, root, framework, site)
}

// RubyCIConfigurationFrom is RubyCIConfigurationForSite for a copy of the
// checkout at source, such as one local validation prepared: the
// datadog-ci release a setup takes from the bundle (a plugin's, or the one
// beside it) is the one source's Gemfile.lock pins, not one the copy's
// bundle gained for local validation.
func RubyCIConfigurationFrom(root, source, framework, site string) RuntimeCheck {
	result := RuntimeCheck{Status: "not applicable", Reason: "No candidate Ruby CI commands found."}
	provider, err := currentCIProvider(root)
	if err != nil {
		return RuntimeCheck{Status: "inconclusive", Reason: err.Error()}
	}
	workflows, err := readProviderWorkflows(provider, root)
	if err != nil {
		return RuntimeCheck{Status: "inconclusive", Reason: err.Error()}
	}
	leaks := sharedSetupLeaks(root, workflows, "ruby", framework)
	for _, workflow := range workflows {
		for _, name := range slices.Sorted(maps.Keys(workflow.Jobs)) {
			job := workflow.Jobs[name]
			if leak, found := sharedSetupLeak(leaks, workflow, name); found {
				result.Jobs = append(result.Jobs, leak)
				continue
			}
			provider := setupProviderFor(provider, job)
			rows, err := runtimeMatrix(job.Strategy.Matrix)
			if err != nil {
				result.Jobs = append(result.Jobs, RuntimeFinding{Workflow: workflow.Path, Job: name, Status: "inconclusive", Reason: err.Error()})
				continue
			}
			for _, row := range rows {
				active, conditionErr := rubyJobActive(job, row)
				if conditionErr == nil && !active {
					continue
				}
				ruby, engine := rubyImageRuntime(job.Image)
				imageRuby := ruby != ""
				// The runtime stays the job's own (its host's) until a step
				// selects one; the user may have stated it.
				hostRuby := rubyImageSelection(job) == "" && runtimeHost(job, row, "Ruby") != ""
				statedRuby := hostRuby && job.Stated["ruby"] != ""
				if statedRuby {
					// Its RubyGems is checked like an image's of that Ruby.
					ruby, imageRuby = job.Stated["ruby"], true
				}
				tracer, action, rubygems, gemsAtSetup := "", "", "", ""
				var setup *ciSetup
				var setupStep runtimeStep
				// expired is the source of a shell-local setup whose shell
				// ended before the step (see ciSetup.shellLocal).
				expired := ""
				var inputs map[string]string
				skippedAction := false
				var actionErr error
				for i, step := range job.Steps {
					if setup != nil && setup.shellLocal && !sameShell(setupStep, step) {
						// Its exports reach only the later commands of its own
						// shell; this step runs in another one.
						expired = setupStep.Source
						tracer, action, actionErr, inputs, setup = "", "", nil, nil, nil
					}
					uses, _, hasVersion := strings.Cut(strings.ToLower(step.Uses), "@")
					current, isSetup := datadogSetup(step)
					active, stepErr := rubyStepActive(workflow, job, step, row)
					if stepErr == nil && !active {
						if selected, err := setupSelectsLanguage(current, row, "ruby"); isSetup && current.Pinned && err == nil && selected {
							skippedAction = true
						}
						continue
					}
					if uses == "ruby/setup-ruby" {
						ruby, engine, tracer, action, actionErr, inputs, rubygems, setup = "", "", "", "", nil, nil, "", nil
						imageRuby = false
						skippedAction = false
						hostRuby, statedRuby = false, false
					}
					if version, selected := step.Runtime["ruby"]; selected && stepErr == nil {
						// A known installer selected Ruby, such as the CircleCI Ruby
						// orb's install; its RubyGems is checked like an image's.
						ruby, engine = rubyImageRuntime("ruby:" + version)
						imageRuby = true
						hostRuby, statedRuby = false, false
					}
					if isSetup {
						tracer, action, actionErr, inputs, setup, expired = "", "", nil, nil, nil, ""
					}
					if version := rubyGemsUpdate(step.Run); version != "" {
						rubygems = version
					}
					if isSetup {
						// The installer checks RubyGems when the setup runs; a later
						// update comes too late.
						gemsAtSetup = rubygems
					}
					if conditionErr == nil && stepErr == nil {
						if uses == "ruby/setup-ruby" && hasVersion {
							ruby, _ = runtimeValue(step.With["ruby-version"], row)
							rubygems = step.With["rubygems"]
							// A missing version may come from .ruby-version, but
							// the runner's implicit defaults are not certified here.
						}
						if isSetup && current.Pinned {
							selected, err := setupSelectsLanguage(current, row, "ruby")
							actionErr = err
							if err == nil && selected {
								action = current.Reference
								setup, setupStep = &current, step
								tracer, _ = runtimeValue(current.Inputs["ruby-tracer-version"], row)
								if current.Floating && tracer == "" {
									// The mechanism uses a datadog-ci the bundle already pins.
									tracer = rubyLockedTracer(source)
								}
								inputs = map[string]string{}
								for key, value := range current.Inputs {
									inputs[key], _ = runtimeValue(value, row)
									if inputs[key] == "" && strings.Contains(value, "${{") {
										// A secret or other expression is set even
										// though its value is unknown statically.
										inputs[key] = value
									}
								}
							}
						}
					}
					resolved, _, resolveErr := resolveVariantStep(workflow, job, step, row, framework)
					resolution := resolveRubyStep(root, workflow, job, resolved, framework)
					if resolution.Review {
						result.Review = append(result.Review, RuntimeFinding{Workflow: workflow.Path, Job: name, Step: stepNumber(step, i), Command: resolved.Run, Status: "not checked", Reason: resolution.Reason, Code: resolution.Code})
						continue
					}
					if !resolution.Matched && resolution.Reason == "" {
						continue
					}
					finding := RuntimeFinding{Location: (commandLocation{Workflow: workflow.Path, Job: name, Matrix: row, Step: stepNumber(step, i), Command: step.Run}).String(), Workflow: workflow.Path, Job: name, Step: stepNumber(step, i), Command: resolved.Run, Runtime: ruby, Action: action, TracerRequested: tracer, setupInputs: inputs, setupProvider: provider, Status: "inconclusive", Reason: rubyMissingSetupReason(provider)}
					if job.SetupUnsupported != "" && setup == nil {
						finding.Reason = unsupportedSetupReason(provider, job, "ruby")
					}
					if setup == nil && expired != "" {
						finding.Reason = "The " + provider.setupName() + " at " + expired + " runs in another shell than this test command, and its exports reach only the later commands of its own shell; run it in the same shell, before the test command."
					}
					if setup != nil {
						finding.setupSupported, finding.setupReadProblem = setup.Supported, setup.Problem
						finding.SetupCaveats = slices.Clone(setup.Caveats)
						if setup.Floating && tracer != "" {
							finding.SetupCaveats = append(finding.SetupCaveats, "datadog-ci version: the "+setup.Reference+" uses the datadog-ci release the repository's Gemfile.lock pins ("+tracer+"), which ddtest validated; it installs the latest release instead if that pin is removed.", rubyPinnedPluginCaveat(setup.Reference))
						}
					}
					// Without a provider setup, the job may set up datadog-ci by
					// hand; it is checked like the setup's inputs. Each test step
					// is checked on its own: its setup reaches no other step.
					action, tracer := action, tracer
					if action == "" && !skippedAction && resolution.Matched && conditionErr == nil && stepErr == nil && resolveErr == nil && !provider.sharedSyntax() {
						rowJob := job
						rowJob.Steps = slices.Clone(job.Steps)
						rowJob.Steps[i] = resolved
						if handWritten := (rubyDiscovery{}).handWrittenSetup(root, provider, workflow, rowJob, i, row, framework, site); handWritten != nil {
							finding.handWritten = handWritten
							finding.Action, finding.TracerRequested = handWritten.Reference, handWritten.Tracer
							finding.AgentReporting = handWritten.reportsThroughAgent()
							if problem := handWritten.problem(); problem != "" {
								finding.Code, finding.Reason = handWritten.code(), problem
							} else {
								action, tracer = handWritten.Reference, handWritten.Tracer
							}
						}
					}
					if hostRuby {
						finding.RuntimeHost, finding.UserStated = runtimeHost(job, row, "Ruby"), statedRuby
					}
					if ruby == "" && engine == "" && job.ImageProblem != "" {
						finding.Reason = rubyUnknownImageReason(provider, job.ImageProblem, setup != nil)
					}
					if conditionErr != nil || stepErr != nil || resolveErr != nil || actionErr != nil || resolution.Reason != "" {
						reasons := []string{resolution.Reason}
						for _, err := range []error{conditionErr, stepErr, resolveErr, actionErr} {
							if err != nil {
								reasons = append(reasons, err.Error())
							}
						}
						// Once the step is resolved, its preload must survive too.
						if reason := rubyRakeOptionsProblem(step.Run); reason != "" {
							reasons = append(reasons, reason)
						}
						finding.Reason = "Ruby CI scope needs review: " + strings.TrimSpace(strings.Join(reasons, "; "))
					} else if action != "" && setup != nil && setup.Floating && setup.Problem == "" && tracer == "" {
						finding.Code, finding.Reason = CodeIncompleteCISetup, rubyFloatingTracerReason(provider)
					} else if ruby != "" && tracer != "" && action != "" {
						finding.Status, finding.Reason = "not checked", "Check the selected Ruby with the bundled tracer's RubyGems requirements and compare tracer releases."
						if reason := rubyActionProblem(finding, site); reason != "" {
							finding.Status, finding.Code, finding.Reason = "inconclusive", CodeIncompleteCISetup, reason
						} else if reason := rubyBesideProblem(source, setup, tracer); reason != "" {
							finding.Status, finding.Code, finding.Reason = "inconclusive", CodeIncompleteCISetup, reason
						} else if reason := rubyWorkspaceRootProblem(root, workflow, job, resolved, setup, provider); reason != "" {
							finding.Status, finding.Code, finding.Reason = "inconclusive", CodeIncompleteCISetup, reason
						} else if reason := rubyGemsResolverProblem(ruby, rubygems, row); !imageRuby && reason != "" && finding.handWritten == nil {
							finding.Status, finding.Reason = "inconclusive", reason
						} else if reason := rubyImageGemsProblem(ruby, gemsAtSetup, provider); imageRuby && reason != "" && finding.handWritten == nil {
							// The installer's RubyGems requirement; a bundle that
							// already locks datadog-ci installs it as locked.
							finding.Status, finding.Reason = "inconclusive", reason
						}
					} else if ruby == "" && hostRuby && action != "" {
						finding.Reason = "The CI Ruby runtime is unknown: it comes from " + finding.RuntimeHost + ", and the configuration selects no Ruby version. Ask the user which Ruby version it runs, then rerun with --ci-runtime; never guess it."
					} else if action == "" && skippedAction {
						finding.Status, finding.Code = "excluded", "excluded_runtime"
						finding.Reason = "The Datadog action is explicitly skipped for this matrix entry. Its tests still run without instrumentation; this runtime is not validated with the tracer."
					} else if action == "" && engine != "" {
						finding.Status, finding.Code = "excluded", "excluded_runtime"
						finding.Reason = "This job runs " + engine + " (image " + job.Image + "), which the tracer cannot instrument, without the " + provider.setupName() + ". Its tests still run without instrumentation; this runtime is not validated with the tracer."
					}
					// An explicitly uninstrumented row has no preload to lose. A
					// hand-written setup's own preload was checked with it.
					bootstrap := rubyBootstrapProblem
					if finding.handWritten != nil {
						bootstrap = func(_ ciWorkflow, _ runtimeJob, step runtimeStep, _ map[string]any, _ ...string) string {
							return rubyRakeOptionsProblem(step.Run)
						}
					}
					if reason := bootstrap(workflow, job, step, row, framework); finding.Status != "excluded" && reason != "" {
						finding.Status, finding.Reason = "inconclusive", reason
					}
					result.Jobs = append(result.Jobs, finding)
				}
			}
		}
	}
	if len(result.Jobs) > 0 {
		result.Status, result.Reason = "inconclusive", "Ruby CI runtime and tracer selections need validation against the local bundle."
	}
	return result
}

// rubyGemsResolverPin is the ruby/setup-ruby input that gives every Ruby 2.7
// row a RubyGems able to resolve the tracer's portable gems.
const rubyGemsResolverPin = "rubygems: ${{ startsWith(matrix.ruby, '2.7') && '3.4.22' || 'default' }}"

// rubyGemsResolverProblem explains why an instrumented Ruby 2.7.x row would
// install the tracer with Ruby 2.7's own RubyGems 3.1, which can select a
// native archive requiring Ruby 3.0. Empty when the row's rubygems input
// statically selects RubyGems 3.2 or later, or the row is not Ruby 2.7.
func rubyGemsResolverProblem(ruby, rubygems string, row map[string]any) string {
	if ruby != "2.7" && !strings.HasPrefix(ruby, "2.7.") {
		return ""
	}
	selected := strings.TrimSpace(rubygems)
	if strings.Contains(selected, "${{") {
		parser := conditionParser{rest: strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(selected, "${{"), "}}")), row: row}
		value, err := parser.expression(0)
		text, known := conditionString(value)
		if err != nil || !known || strings.TrimSpace(parser.rest) != "" {
			return "The rubygems input of ruby/setup-ruby could not be resolved for this Ruby " + ruby + " entry; use " + rubyGemsResolverPin + " (with the actual axis name)."
		}
		selected = text
	}
	parts := strings.SplitN(selected, ".", 3)
	if len(parts) >= 2 {
		major, majorErr := strconv.Atoi(parts[0])
		minor, minorErr := strconv.Atoi(parts[1])
		if majorErr == nil && minorErr == nil && (major > 3 || major == 3 && minor >= 2) {
			return ""
		}
	}
	return "Ruby " + ruby + " installs the tracer with RubyGems 3.1, which can select a native gem requiring Ruby 3.0. Set " + rubyGemsResolverPin + " on ruby/setup-ruby (with the actual axis name) so every 2.7.x entry is covered."
}

func rubyBootstrapProblem(workflow ciWorkflow, job runtimeJob, step runtimeStep, row map[string]any, frameworks ...string) string {
	env := map[string]string{}
	for _, layer := range []map[string]string{workflow.Env, job.Env, step.Env} {
		maps.Copy(env, layer)
	}
	// The installer replaces RUBYOPT in the job's shell: options the job
	// set before it must be restored after it.
	if options := step.Env["RUBYOPT"]; strings.Contains(options, rubyInstallerPreload) {
		for _, layer := range []map[string]string{workflow.Env, job.Env} {
			for _, option := range strings.Fields(layer["RUBYOPT"]) {
				if !slices.Contains(strings.Fields(options), option) {
					provider := activeOrDefaultCIProvider()
					if provider.sharedSyntax() {
						return "The Datadog setup script replaces RUBYOPT, dropping the job's " + option + "; restore it after the setup entry with export RUBYOPT=\"$RUBYOPT " + layer["RUBYOPT"] + "\"."
					}
					terms := provider.setupTerms()
					return "The " + provider.setupName() + " replaces RUBYOPT, dropping the job's " + option + "; restore it after " + terms.SetupEntry + " with " + terms.Persist(`export RUBYOPT="$RUBYOPT `+layer["RUBYOPT"]+`"`) + "."
				}
			}
		}
	}
	if reason := rubyRakeOptionsProblem(step.Run); reason != "" {
		return reason
	}
	if options, overridden := env["RUBYOPT"]; overridden {
		if !strings.Contains(options, "datadog/ci/auto_instrument") && !strings.Contains(options, "${{ env.RUBYOPT }}") && !strings.Contains(options, "${{env.RUBYOPT}}") {
			if provider := activeOrDefaultCIProvider(); !provider.sharedSyntax() {
				return "The Ruby test environment replaces the RUBYOPT the " + provider.setupName() + " exports, without its Datadog preload. Extend it instead (" + provider.setupTerms().Persist(`export RUBYOPT="$RUBYOPT ..."`) + "), preserving the customer's Ruby options."
			}
			return "The Ruby test environment overrides the action's RUBYOPT without its Datadog preload. Preserve the instrumentation and the customer's Ruby options."
		}
	}
	keys := []string{"DD_CIVISIBILITY_ENABLED", "DD_TRACE_ENABLED"}
	if len(frameworks) > 0 {
		keys = append(keys, "DD_TRACE_"+strings.ToUpper(frameworks[0])+"_ENABLED")
	}
	for _, key := range keys {
		raw, set := env[key]
		if !set {
			continue
		}
		// A matrix entry can disable instrumentation for its own row only.
		value, err := runtimeValue(raw, row)
		if err != nil {
			return "Ruby CI instrumentation setting " + key + " needs review: " + err.Error()
		}
		if value = strings.ToLower(strings.TrimSpace(value)); value == "false" || value == "0" {
			return "Ruby CI instrumentation is explicitly disabled by " + key
		}
	}
	return ""
}

// rubyRakeOptions reads a rake invocation's RUBYOPT=... argument that
// replaces the preload, and returns the options it sets.
func rubyRakeOptions(command string) (string, bool) {
	reason := rubyRakeOptionsProblem(command)
	if reason == "" {
		return "", false
	}
	_, options, _ := strings.Cut(reason, `RUBYOPT="$RUBYOPT `)
	return strings.TrimSuffix(options, `".`), true
}

// rubyRakeOptionsProblem explains a rake invocation whose RUBYOPT=...
// argument replaces the Datadog preload in the environment of the tests rake
// runs, as in bundle exec rake RUBYOPT='--enable-frozen-string-literal'.
// Options that keep the inherited RUBYOPT, or the preload itself, pass.
func rubyRakeOptionsProblem(command string) string {
	file, ok := parseCIShell(command)
	if !ok {
		return ""
	}
	reason := ""
	syntax.Walk(file, func(node syntax.Node) bool {
		call, isCall := node.(*syntax.CallExpr)
		if !isCall || reason != "" {
			return reason == ""
		}
		rake := -1
		for i, word := range call.Args {
			if filepath.Base(word.Lit()) == "rake" {
				rake = i
				break
			}
		}
		if rake < 0 {
			return true
		}
		for _, word := range call.Args[rake+1:] {
			text := shellText(word)
			value, isOption := strings.CutPrefix(text, "RUBYOPT=")
			if !isOption || strings.Contains(value, "datadog/ci/auto_instrument") || strings.Contains(value, "$RUBYOPT") || strings.Contains(value, "${RUBYOPT}") || strings.Contains(value, "env.RUBYOPT") {
				continue
			}
			var prefix []string
			for _, earlier := range call.Args[:rake+1] {
				prefix = append(prefix, earlier.Lit())
			}
			options := strings.Trim(value, `'"`)
			reason = strings.Join(prefix, " ") + " sets " + text + " as a rake argument, which replaces RUBYOPT, and with it the Datadog preload, for the tests rake runs. Keep the preload by extending it: RUBYOPT=\"$RUBYOPT " + options + "\"."
			return false
		}
		return true
	})
	return reason
}

// rubyLockedTracer is the datadog-ci release the Gemfile.lock at the checkout
// root pins, or empty.
func rubyLockedTracer(root string) string {
	data, err := os.ReadFile(filepath.Join(root, "Gemfile.lock"))
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if version, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "    datadog-ci ("); ok {
			version = strings.TrimSuffix(version, ")")
			if exactRubyRelease.MatchString(version) {
				return version
			}
		}
	}
	return ""
}

// rubyPinnedPluginCaveat is how a setup that installs datadog-ci only when
// the bundle lacks it (the Datadog Jenkins plugin) behaves with the pin, as
// a real Jenkins run showed: it finds the pinned gem only once bundle
// install has run on the agent.
func rubyPinnedPluginCaveat(reference string) string {
	return "With datadog-ci pinned, the " + reference + " finds it only after bundle install has run in the build: the steps before it get no Datadog variables (for each one it logs ERROR: [datadog] with a stack trace and tries again at the next step), so instrumentation starts at the first step after bundle install, and each of those attempts still runs bundle config set frozen false, which writes BUNDLE_FROZEN: \"false\" to the workspace's .bundle/config (or ~/.bundle/config without one). The tests are instrumented when they run after bundle install."
}

// rubyBesideProblem explains why a setup that installs datadog-ci tracer
// cannot rely on that release while the build also runs another Datadog
// setup for Ruby in the same workspace (see ciSetup.Beside), such as the
// Datadog Jenkins plugin: unless Gemfile.lock pins datadog-ci, the plugin
// runs bundle add datadog-ci there, which puts the latest release in the
// Gemfile, and the installer then uses the bundle's release instead.
func rubyBesideProblem(root string, setup *ciSetup, tracer string) string {
	if setup == nil || setup.Beside == "" || setup.Floating {
		return ""
	}
	switch locked := rubyLockedTracer(root); {
	case locked == "":
		return "The build also runs " + setup.Beside + ", for Ruby in the same workspace: without datadog-ci pinned in Gemfile.lock, it runs bundle add datadog-ci there, which puts the latest release in the Gemfile, and the installer then uses that release instead of datadog-ci " + tracer + ". Pin it: add gem \"datadog-ci\", \"" + tracer + "\", group: :test to the Gemfile at the checkout root and run bundle lock, so Gemfile.lock pins it, then commit both."
	case locked != tracer:
		return "Gemfile.lock pins datadog-ci " + locked + ", which the installer uses instead of the setup snippet's " + tracer + "; set DD_SET_TRACER_VERSION_RUBY=\"" + locked + "\" in it."
	}
	return ""
}

// rubyFloatingTracerReason asks to pin datadog-ci in the bundle, which a
// setup that cannot pin the tracer itself (the Datadog Jenkins plugin) uses.
func rubyFloatingTracerReason(provider ciProvider) string {
	return "The " + provider.setupName() + " runs bundle add datadog-ci, which unfreezes the bundle and installs the latest datadog-ci release when each build runs, unless the bundle already has datadog-ci. Pin it: add gem \"datadog-ci\", \"<exact release>\" (such as " + rubyExampleRelease + ") to the Gemfile at the checkout root and run bundle lock, so Gemfile.lock pins the release ddtest validates."
}

// rubyWorkspaceRootProblem explains why a setup that configures the tracer
// from the checkout root (the Datadog Jenkins plugin runs bundle show
// datadog-ci there) does not reach the bundle a test step uses: tests in
// another directory, a BUNDLE_GEMFILE, or no Gemfile at the root.
func rubyWorkspaceRootProblem(root string, workflow ciWorkflow, job runtimeJob, step runtimeStep, setup *ciSetup, provider ciProvider) string {
	if setup == nil || !setup.WorkspaceRoot {
		return ""
	}
	if directory := stepDirectory(workflow, job, step); directory != "" && directory != "." {
		return "The " + provider.setupName() + " adds datadog-ci from the checkout root's bundle, but this test command runs in " + directory + "; run the tests from the checkout root with its Gemfile, or set up Test Optimization for them manually."
	}
	for _, env := range []map[string]string{workflow.Env, job.Env, step.Env} {
		if gemfile, set := env["BUNDLE_GEMFILE"]; set {
			return "The " + provider.setupName() + " adds datadog-ci from the checkout root's Gemfile, but this test command selects BUNDLE_GEMFILE=" + gemfile + "; run the tests with the root Gemfile, or set up Test Optimization for them manually."
		}
	}
	if _, err := os.Stat(filepath.Join(root, "Gemfile")); err != nil {
		return "The " + provider.setupName() + " adds datadog-ci from a Gemfile at the checkout root, and this repository has none."
	}
	return ""
}

// rubyMissingSetupReason asks for a static Ruby and an exact tracer release
// in the provider's setup before a test step.
func rubyMissingSetupReason(provider ciProvider) string {
	if provider.sharedSyntax() {
		return "Select a static Ruby version and exact ruby-tracer-version in a Datadog action before this test step; validate other installs separately."
	}
	return "Run the " + provider.setupName() + " with an exact " + provider.setupInput("ruby-tracer-version") + " before this test command, in a job whose image selects a static Ruby version (such as ruby:3.3); validate other installs separately."
}

// rubyUnknownImageReason explains a job whose Ruby is unknown because its
// provider could not resolve the container image, naming that cause.
func rubyUnknownImageReason(provider ciProvider, problem string, configured bool) string {
	if configured {
		return "The " + provider.setupName() + " runs before this test command, but this job's Ruby version is unknown: " + problem + ". Validate this job's Ruby separately, or make its image select a static Ruby version (such as ruby:3.3)."
	}
	return rubyMissingSetupReason(provider) + " This job's Ruby version is unknown: " + problem + "."
}

// rubyImage matches official Ruby images (ruby:3.3, ruby:3.3.6-slim,
// docker.io/library/ruby:3.2-alpine), CircleCI's (cimg/ruby:3.3.6,
// circleci/ruby:2.7-node) and the alternative engines' images.
var rubyImage = regexp.MustCompile(`^(?:cimg/|circleci/|(?:docker\.io/)?(?:library/)?)(ruby|jruby|truffleruby|ghcr\.io/graalvm/truffleruby[a-z-]*|flavorjones/truffleruby):([^@]+)(?:@.*)?$`)

// rubyImageRuntime is the Ruby version a CI job's image selects, or the
// engine the tracer cannot instrument (JRuby, TruffleRuby, Ruby head). Both
// are empty when the image selects no static Ruby: no image, another image,
// a floating tag such as latest, or an unresolved variable other than a
// registry prefix (see mirroredImage).
func rubyImageRuntime(image string) (version, engine string) {
	match := rubyImage.FindStringSubmatch(mirroredImage(image))
	if match == nil {
		return "", ""
	}
	name, tag := match[1], match[2]
	if name == "jruby" {
		return "", "JRuby"
	}
	if name != "ruby" {
		return "", "TruffleRuby"
	}
	if tag == "head" || strings.HasPrefix(tag, "head-") || tag == "master" {
		return "", "Ruby head"
	}
	version, _, _ = strings.Cut(tag, "-")
	if !rubyImageVersion.MatchString(version) {
		return "", ""
	}
	return version, ""
}

var rubyImageVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+(?:\.[0-9]+)?$`)

// rubyGemsUpdate is the RubyGems release a gem update --system step
// installs, or "".
func rubyGemsUpdate(run string) string {
	words, err := shellquote.Split(strings.TrimSpace(run))
	if err != nil || len(words) != 4 || words[0] != "gem" || words[1] != "update" || words[2] != "--system" {
		return ""
	}
	return words[3]
}

// rubyImageGemsProblem explains why a Ruby 2.7 or 3.0 image cannot run the
// installer: they ship RubyGems older than the 3.3.22 it requires, unless an
// earlier step updates RubyGems.
func rubyImageGemsProblem(ruby, rubygems string, provider ciProvider) string {
	if ruby != "2.7" && !strings.HasPrefix(ruby, "2.7.") && ruby != "3.0" && !strings.HasPrefix(ruby, "3.0.") {
		return ""
	}
	if parts := strings.SplitN(rubygems, ".", 3); len(parts) == 3 {
		major, majorErr := strconv.Atoi(parts[0])
		minor, minorErr := strconv.Atoi(parts[1])
		patch, patchErr := strconv.Atoi(strings.SplitN(parts[2], ".", 2)[0])
		if majorErr == nil && minorErr == nil && patchErr == nil && (major > 3 || major == 3 && (minor > 3 || minor == 3 && patch >= 22)) {
			return ""
		}
	}
	return "The Ruby " + ruby + " image ships RubyGems older than 3.3.22, which the " + provider.setupName() + "'s installer requires. Run gem update --system 3.4.22 before it in this job."
}

var rubyDatabaseTask = regexp.MustCompile(`^db:[a-z0-9_:]+$`)

// rubyDatabaseSetup resolves a step that only runs Rails database tasks, as in
// RAILS_ENV=test bin/rails db:create db:schema:load: they prepare the test
// database, which CI sets up and local validation doesn't replay, and they
// can't start tests. A repository Rakefile or task file that names the
// framework's task may hook one into them, so it stays unresolved.
func rubyDatabaseSetup(root, directory, run, framework string) (commandResolution, bool) {
	parts, err := staticCommands(run)
	if err != nil || len(parts) != 1 {
		return commandResolution{}, false
	}
	words := parts[0]
	for len(words) > 0 && shellAssignment(words[0]) {
		words = words[1:]
	}
	if len(words) > 2 && words[0] == "bundle" && words[1] == "exec" {
		words = words[2:]
	}
	if len(words) < 2 || !slices.Contains([]string{"rails", "bin/rails", "./bin/rails", "rake", "bin/rake", "./bin/rake"}, words[0]) {
		return commandResolution{}, false
	}
	var tasks []string
	for _, word := range words[1:] {
		switch {
		case rubyDatabaseTask.MatchString(word):
			tasks = append(tasks, word)
		case shellAssignment(word) || word == "--trace":
		default:
			return commandResolution{}, false
		}
	}
	if len(tasks) == 0 {
		return commandResolution{}, false
	}
	own := "spec"
	if framework == "minitest" {
		own = "test"
	}
	// Task files may extend the database tasks, and seeds run with them.
	names := regexp.MustCompile(`\b(?:` + own + `|` + framework + `)\b`)
	for _, base := range slices.Compact([]string{filepath.Join(root, directory), root}) {
		var files []string
		for _, tree := range []string{"lib/tasks", "db/seeds"} {
			_ = filepath.WalkDir(filepath.Join(base, tree), func(path string, entry os.DirEntry, err error) error {
				if err == nil && !entry.IsDir() && (strings.HasSuffix(path, ".rake") || strings.HasSuffix(path, ".rb")) {
					files = append(files, path)
				}
				return nil
			})
		}
		for _, file := range append([]string{filepath.Join(base, "Rakefile"), filepath.Join(base, "db", "seeds.rb")}, files...) {
			data, err := os.ReadFile(file)
			if err != nil {
				continue
			}
			text := string(data)
			seeds := strings.Contains(filepath.ToSlash(file), "/db/seeds")
			if (seeds || strings.Contains(text, "db:") || strings.Contains(text, ":db")) && names.MatchString(text) {
				relative, _ := filepath.Rel(root, file)
				return unresolvedCommand("Rails database task " + strings.Join(tasks, " ") + " runs before the tests, but " + filepath.ToSlash(relative) + " extends database tasks or seeds and names " + framework + ", so ddtest can't tell whether it runs tests: " + run), true
			}
		}
	}
	return commandResolution{Review: true, Reason: "Rails database setup (" + strings.Join(tasks, " ") + ") prepares the test database; it can't start " + framework + ". CI's database setup is not replayed: prepare the same test database locally before validation."}, true
}
