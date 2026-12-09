// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package onboard

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/kballard/go-shellquote"
	"mvdan.cc/sh/v3/syntax"
)

var shellMatrixScalar = regexp.MustCompile(`^[a-zA-Z0-9_./@:+ -]*$`)

const maxInterpolatedCommand = 16384

// Substitute expressions that resolve statically from known scalar matrix data,
// such as ${{ matrix.script || format('test:{0}', matrix.suite) }}, never evaluating
// shell code. Reject shell metacharacters rather than changing the command's
// quoting. Other expressions stay in place for the caller to report.
func interpolateMatrix(command string, row map[string]any) (string, error) {
	if row == nil {
		return command, nil
	}
	if len(command) > maxInterpolatedCommand {
		return command, fmt.Errorf("CI command exceeds %d characters", maxInterpolatedCommand)
	}
	// A runtime-computed axis holds a placeholder, not its value. Never select
	// a branch by comparing against it.
	var computed []string
	for key, value := range row {
		if value == computedAxisValue(key) {
			computed = append(computed, key)
		}
	}
	original := command
	var result strings.Builder
	for {
		literal, expression, found := strings.Cut(command, "${{")
		result.WriteString(literal)
		if !found {
			break
		}
		reference := workflowExpression.FindString("${{" + expression)
		p := conditionParser{rest: expression, row: row}
		value, err := p.expression(0)
		closed := err == nil && p.take("}}")
		// A quoted }} ends the reference early; also check all the parser read.
		read := "${{" + expression[:len(expression)-len(p.rest)]
		text := cmp.Or(reference, "${{"+expression)
		if len(read) > len(text) {
			text = read
		}
		if readsComputedAxis(text, computed, row) || readsComputedAxis(read, computed, row) {
			return original, fmt.Errorf("CI expression reads a matrix axis computed at runtime: %s", text)
		}
		if !closed {
			if reference == "" {
				result.WriteString("${{" + expression)
				break
			}
			result.WriteString(reference)
			command = expression[len(reference)-len("${{"):]
			continue
		}
		// Render values as the runner does, for example 1000000, not 1e+06.
		rendered, scalar := conditionString(value)
		if !scalar {
			return original, fmt.Errorf("CI expression must resolve to a scalar: %s", reference)
		}
		if !shellMatrixScalar.MatchString(rendered) {
			return original, fmt.Errorf("matrix substitution requires shell quoting review: %s", reference)
		}
		result.WriteString(rendered)
		if result.Len() > maxInterpolatedCommand {
			return original, fmt.Errorf("resolved CI command exceeds %d characters", maxInterpolatedCommand)
		}
		command = p.rest
	}
	return result.String(), nil
}

func conditionEnvironment(workflow ciWorkflow, job runtimeJob, step runtimeStep, row map[string]any) map[string]string {
	values := map[string]string{}
	for _, layer := range []map[string]string{workflow.Env, job.Env, step.Env} {
		maps.Copy(values, layer)
	}
	for key, value := range values {
		resolved, err := runtimeValue(value, row)
		if err != nil {
			if contextual, known := job.Context[strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(value), "${{"), "}}"))]; known {
				resolved, err = contextual, nil
			}
		}
		if err != nil || strings.ContainsRune(resolved, 0) {
			delete(values, key)
		} else {
			values[key] = resolved
		}
	}
	for key, value := range job.Context {
		if strings.Contains(key, ".") {
			values["\x00"+key] = value
		}
	}
	return values
}

var workflowExpression = regexp.MustCompile(`\$\{\{.*?\}\}`)

// A shell parameter reference such as $FEATURES or ${FEATURES}.
var shellVariable = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)`)

// Without an explicit shell, GitHub runs Windows steps with PowerShell. Only a
// statically known Windows label changes the default; Bash is used elsewhere.
func runnerDefaultShell(job runtimeJob, row map[string]any) string {
	for _, label := range runnerLabels(job.RunsOn) {
		resolved, err := interpolateMatrix(label, row)
		if err == nil && strings.Contains(strings.ToLower(resolved), "windows") {
			return "pwsh"
		}
	}
	return ""
}

func supportedCIShell(shell string) bool {
	if shell == "" || shell == "bash" || shell == "sh" {
		return true
	}
	words, err := shellquote.Split(shell)
	if err != nil || len(words) < 2 || !slices.Contains([]string{"bash", "sh"}, words[0]) || words[len(words)-1] != "{0}" {
		return false
	}
	for i := 1; i < len(words)-1; i++ {
		switch words[i] {
		case "-o", "-eo":
			i++
			if i >= len(words)-1 || words[i] != "pipefail" {
				return false
			}
		case "-e", "-l", "--login", "--noprofile", "--norc":
		default:
			return false
		}
	}
	return true
}

func shellText(node syntax.Node) string {
	var text strings.Builder
	_ = syntax.NewPrinter().Print(&text, node)
	return text.String()
}

func parseCIShell(command string) (*syntax.File, bool) {
	if len(command) > 16384 {
		return nil, false
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	return file, err == nil
}

// Enumerate both literal branches of a read-only npm package-presence check.
// Each original command is validated locally; no shell condition is executed or
// assumed true based on the evaluator's installed dependencies.
func resolveCIShell(root string, workflow ciWorkflow, job runtimeJob, step runtimeStep, framework string) (commandResolution, bool) {
	file, ok := parseCIShell(step.Run)
	if !ok {
		return commandResolution{}, false
	}
	if len(file.Stmts) == 1 {
		stmt := file.Stmts[0]
		branch, ok := stmt.Cmd.(*syntax.IfClause)
		if ok && len(stmt.Redirs) == 0 && !stmt.Background && !stmt.Negated && npmPresenceCondition(branch.Cond) && branch.Else != nil && len(branch.Else.Cond) == 0 {
			var result commandResolution
			for _, body := range [][]*syntax.Stmt{branch.Then, branch.Else.Then} {
				var commands []string
				for _, entry := range body {
					commands = append(commands, shellText(entry))
				}
				child := step
				child.Run = strings.Join(commands, "\n")
				part := resolveTestStep(root, workflow, job, child, "javascript", framework)
				if part.Reason != "" || !part.Matched {
					return commandResolution{}, false
				}
				result.Matched = true
				result.Tests = append(result.Tests, part.Tests...)
				// Only one branch executes in CI. Keep each branch's builds
				// on its own tests, never as combined preparation for later steps.
				if len(part.Builds) > 0 {
					result.Setup = append(result.Setup, "Conditional build preparation requires separate validation: "+child.Run)
				}
				result.Setup = append(result.Setup, part.Setup...)
				result.ReviewReason = joinDiagnostic(result.ReviewReason, part.ReviewReason)
			}
			result.Evidence = "Both branches of the npm package-presence condition; original commands retained."
			return result, true
		}
	}
	if knownCISetup(file) {
		changesRuntime := false
		syntax.Walk(file, func(n syntax.Node) bool {
			if call, ok := n.(*syntax.CallExpr); ok && len(call.Args) > 1 && call.Args[0].Lit() == "nvm" && slices.Contains([]string{"install", "use"}, call.Args[1].Lit()) {
				changesRuntime = true
			}
			return true
		})
		if changesRuntime && nvmRuntime(step.Run) == "" {
			return unresolvedCommand("NVM runtime selection could not be resolved; preserve this setup and review it."), true
		}
		var setup []string
		syntax.Walk(file, func(node syntax.Node) bool {
			if call, ok := node.(*syntax.CallExpr); ok && mutatesCIFiles(shellText(call)) {
				setup = append(setup, "CI file or dependency changes require separate validation: "+shellText(call))
			}
			if redirect, ok := node.(*syntax.Redirect); ok && redirect.Op == syntax.AppOut {
				target := strings.Trim(shellText(redirect.Word), `"`)
				if (target == "$GITHUB_PATH" || target == "${GITHUB_PATH}") && persistedNVMRuntime(step.Run) == "" {
					setup = append(setup, "CI PATH changes require separate validation: "+step.Run)
				}
			}
			return true
		})
		return commandResolution{Review: true, Reason: "Recognized runtime/dependency/environment setup, not a test entry point. CI setup itself is not executed locally.", Setup: setup}, true
	}
	return commandResolution{}, false
}

func npmPresenceCondition(stmts []*syntax.Stmt) bool {
	if len(stmts) != 1 || len(stmts[0].Redirs) != 0 || stmts[0].Negated {
		return false
	}
	binary, ok := stmts[0].Cmd.(*syntax.BinaryCmd)
	if !ok || binary.Op != syntax.Pipe {
		return false
	}
	left, e1 := shellquote.Split(shellText(binary.X))
	right, e2 := shellquote.Split(shellText(binary.Y))
	return e1 == nil && e2 == nil && len(left) == 4 && left[0] == "npm" && left[1] == "-ps" && left[2] == "ls" && len(right) == 3 && right[0] == "grep" && right[1] == "-q" && right[2] == left[3]
}

// This legacy workaround rewrites only the installed npm launcher shebang. Its
// exact shape matters: arbitrary sed rewrites cannot be treated as metadata.
const npmShebangRepair = `sed -i '1s;^.*$;'"$(printf '#!%q' "$(nvm which npm)")"';' "$(readlink -f "$(which npm)")"`

func knownCISetup(file *syntax.File) bool {
	valid, calls := true, 0
	syntax.Walk(file, func(node syntax.Node) bool {
		if !valid {
			return false
		}
		switch part := node.(type) {
		case *syntax.Stmt:
			valid = !part.Background && !part.Coprocess && !part.Disown
			for _, redir := range part.Redirs {
				target := strings.Trim(shellText(redir.Word), `"`)
				valid = valid && ((redir.Op == syntax.AppOut && (target == "$GITHUB_OUTPUT" || target == "${GITHUB_OUTPUT}" || target == "$GITHUB_PATH" || target == "${GITHUB_PATH}")) || redir.Op == syntax.WordHdoc)
			}
		case *syntax.ForClause, *syntax.WhileClause, *syntax.FuncDecl, *syntax.CaseClause, *syntax.ArithmCmd, *syntax.ProcSubst:
			valid = false
		case *syntax.DeclClause:
			valid = len(part.Assigns) == 0
		case *syntax.CallExpr:
			calls++
			valid = calls <= 64 && len(part.Assigns) == 0 && setupCall(part)
		}
		return valid
	})
	return valid && calls > 0
}

func setupCall(call *syntax.CallExpr) bool {
	if len(call.Args) == 0 {
		return false
	}
	name := call.Args[0].Lit()
	text := shellText(call)
	if name == "sed" {
		return text == npmShebangRepair
	}
	if name == "dirname" {
		return strings.HasPrefix(text, `dirname "$(nvm which `) && strings.HasSuffix(text, `)"`)
	}
	if name == "readlink" {
		return text == `readlink -f "$(which npm)"`
	}
	if name == "echo" || name == "printf" {
		return outputOnlyCall(call)
	}
	words, err := staticCommands(text)
	if err != nil || len(words) != 1 {
		return false
	}
	args := words[0]
	switch name {
	case ":":
		return len(args) == 1
	case "nvm":
		if len(args) < 3 || !slices.Contains([]string{"install", "use", "which"}, args[1]) {
			return false
		}
		for _, arg := range args[2:] {
			if arg != "--default" && arg != "--alias=npm" && arg != "npm" && !numericNode.MatchString(arg) {
				return false
			}
		}
		return true
	case "which":
		return slices.Equal(args, []string{"which", "npm"})
	case "node":
		return slices.Equal(args, []string{"node", "-v"}) || (len(args) == 3 && args[1] == "-pe" && args[2] == `Object.keys(require("./package").devDependencies).join("\n")`)
	case "npm":
		if len(args) > 1 && slices.Contains([]string{"-v", "--version", "install", "rm"}, args[1]) {
			return true
		}
		if len(args) > 2 && slices.Contains([]string{"-s", "-ps"}, args[1]) && args[2] == "ls" {
			return true
		}
		if len(args) >= 4 && args[1] == "config" && slices.Contains([]string{"get", "set"}, args[2]) && slices.Contains([]string{"package-lock", "shrinkwrap", "strict-ssl"}, args[3]) {
			return true
		}
	case "cut":
		return slices.Equal(args, []string{"cut", "-d.", "-f1"}) || slices.Equal(args, []string{"cut", "-d.", "-f2"})
	case "grep":
		return len(args) == 3 && (args[1] == "-q" || args[1] == "-E")
	case "sort":
		return slices.Equal(args, []string{"sort", "-r"})
	case "xargs":
		return slices.Equal(args, []string{"xargs", "-n1", "npm", "rm", "--silent", "--save-dev"})
	case "awk":
		return len(args) == 3 && args[1] == "-F[ @]" && args[2] == `NR>1 && $2 { print "" $2 "=" $3 }`
	}
	return false
}

// Read the explicitly selected NVM runtime only when the complete step is known
// setup. Secondary installs may provide npm for a legacy runtime; conflicting
// runtime selections are never inferred from a first matching line.
func nvmRuntime(command string) string {
	file, ok := parseCIShell(command)
	if !ok || !knownCISetup(file) || len(file.Stmts) == 0 {
		return ""
	}
	first, err := staticCommands(shellText(file.Stmts[0]))
	if err != nil || len(first) != 1 {
		return ""
	}
	args := first[0]
	if len(args) < 3 || args[0] != "nvm" || args[1] != "install" {
		return ""
	}
	node := args[len(args)-1]
	if !numericNode.MatchString(node) {
		return ""
	}
	valid := true
	syntax.Walk(file, func(n syntax.Node) bool {
		if call, ok := n.(*syntax.CallExpr); ok && call.Args[0].Lit() == "nvm" {
			words, _ := shellquote.Split(shellText(call))
			if len(words) >= 3 && (words[1] == "use" || words[1] == "install" && !slices.Contains(words, "--alias=npm")) {
				valid = valid && words[len(words)-1] == node
			}
		}
		return true
	})
	if valid {
		return node
	}
	return ""
}

// runnerLabels lists runs-on labels in scalar, list and {group, labels} forms.
func runnerLabels(runsOn any) []string {
	var labels []string
	var collect func(any)
	collect = func(value any) {
		switch value := value.(type) {
		case string:
			labels = append(labels, value)
		case []any:
			for _, item := range value {
				collect(item)
			}
		case map[string]any:
			collect(value["labels"])
			collect(value["group"])
		}
	}
	collect(runsOn)
	return labels
}

// A shell-local nvm use does not affect later steps. This exact append persists
// the selected installation directory for GitHub's next shell. Extra PATH writes
// or conflicting runtime selections remain unresolved.
func persistedNVMRuntime(command string) string {
	node := nvmRuntime(command)
	if node == "" {
		return ""
	}
	file, _ := parseCIShell(command)
	writes := 0
	valid := true
	syntax.Walk(file, func(n syntax.Node) bool {
		stmt, ok := n.(*syntax.Stmt)
		if !ok {
			return true
		}
		for _, redirect := range stmt.Redirs {
			target := strings.Trim(shellText(redirect.Word), `"`)
			if target != "$GITHUB_PATH" && target != "${GITHUB_PATH}" {
				continue
			}
			writes++
			call, ok := stmt.Cmd.(*syntax.CallExpr)
			valid = valid && ok && redirect.Op == syntax.AppOut && redirect.N == nil && len(stmt.Redirs) == 1 && len(call.Assigns) == 0 && shellText(call) == `dirname "$(nvm which `+node+`)"`
		}
		return true
	})
	if valid && writes == 1 && len(file.Stmts) > 1 && len(file.Stmts[len(file.Stmts)-1].Redirs) == 1 {
		return node
	}
	return ""
}

const (
	rowWindows = "windows"
	rowOther   = "other"
)

// windowsRunner reports whether step may run on Windows, where npm runs
// package scripts with cmd.exe rather than sh. A step resolved for one matrix
// row follows that row's runner; otherwise any Windows row of job counts, and
// so does a runner that can't be resolved statically.
func windowsRunner(job runtimeJob, step runtimeStep) bool {
	if step.windowsShell || step.rowRunner == rowWindows {
		return true
	}
	if step.rowRunner == rowOther {
		return false
	}
	windows, _, err := setupWindowsRunner(job)
	return windows || err != nil || runnerDefaultShell(job, nil) == "pwsh"
}

// matrixRowRunner resolves job's runner for one matrix row: rowWindows,
// rowOther, or empty when there is no row or a label can't be resolved.
func matrixRowRunner(job runtimeJob, row map[string]any) string {
	if row == nil {
		return ""
	}
	labels, ok := rowRunnerLabels(job, row)
	if !ok {
		return ""
	}
	runner := rowOther
	for _, label := range labels {
		if strings.Contains(strings.ToLower(label), "windows") {
			runner = rowWindows
		}
	}
	return runner
}

// rowRunnerLabels resolves job's runs-on labels for one matrix row (nil: the
// job without a row); ok is false when there is none or a label can't be
// resolved statically.
func rowRunnerLabels(job runtimeJob, row map[string]any) ([]string, bool) {
	labels := runnerLabels(job.RunsOn)
	if len(labels) == 0 {
		return nil, false
	}
	resolved := make([]string, 0, len(labels))
	for _, label := range labels {
		value, err := runtimeValue(label, row)
		if err != nil || value == "" {
			return nil, false
		}
		resolved = append(resolved, value)
	}
	return resolved, true
}
