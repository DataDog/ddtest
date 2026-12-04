// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package onboard

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
	"mvdan.cc/sh/v3/syntax"
)

// circleSetupOrb is Datadog's Test Optimization orb, and circleSetupAlias
// the alias its README declares it under. Its autoinstrument command runs
// the same installer as the other setup mechanisms and appends what it
// exports to $BASH_ENV, so every later step of the job sees it.
const (
	circleSetupOrb   = "datadog/test-optimization-circleci-orb"
	circleSetupAlias = "test-optimization-circleci-orb"
	// circleSetupReference is the reference ddtest prescribes: the moving
	// major, which receives reviewed v2 releases.
	circleSetupReference = circleSetupOrb + "@2"
)

// circleSetupVersion is an orb reference ddtest validates: the moving v2
// major or an exact v2 release. v1, dev: and volatile references are not.
var circleSetupVersion = regexp.MustCompile(`^2(?:\.[0-9]+\.[0-9]+)?$`)

// circleSetup reads the orb step's parameters as setup inputs: languages,
// site, service, <language>_tracer_version as <language>-tracer-version and
// <language>_instrumented_build_system as <language>-instrumented-build-system.
// A parameter ddtest cannot resolve stays unresolved.
func (c *circleConfig) circleSetup(orb circleOrb, arguments map[string]*yaml.Node, scope *circleScope) ciSetup {
	setup := ciSetup{Reference: orb.reference, Pinned: orb.version != "", Supported: circleSetupVersion.MatchString(orb.version), shaped: true, Inputs: map[string]string{}}
	for key, value := range arguments {
		text := c.substitute(gitLabScalar(value), scope)
		if circleReads(text) || gitLabAlias(value).Kind != yaml.ScalarNode {
			text = unresolvedCIValue(text)
		}
		input := key
		if language, ok := strings.CutSuffix(key, "_tracer_version"); ok && language != "" {
			input = language + "-tracer-version"
		}
		if language, ok := strings.CutSuffix(key, "_instrumented_build_system"); ok && language != "" {
			input = language + "-instrumented-build-system"
		}
		setup.Inputs[input] = text
	}
	return setup
}

// circleSnippetForm is the fallback setup's form in CircleCI jobs (see
// imageFallback): it runs in the run step that runs the tests.
var circleSnippetForm = snippetForm{provider: circleCIProvider, job: true}

// circleSetupProblem explains why the orb cannot set up the job it runs in:
// its exports reach later steps only through Bash, and it downloads the
// installer with curl or wget.
func circleSetupProblem(job *circleJob, conditional string, curl bool) string {
	switch {
	case job.legacy:
		return "The configuration declares version 2, where CircleCI rejects orbs; set version: 2.1, which reads version 2 configurations the same way."
	case job.keyProblem:
		return "The job's configuration sets DD_API_KEY in an environment mapping; never commit the key, and CircleCI sets such values as written: remove it and store DD_API_KEY in the CircleCI project settings or a context."
	case conditional != "":
		return "The Datadog orb step runs only under a condition ddtest cannot decide locally (" + conditional + "); run it unconditionally before the tests."
	case job.imageProblem != "":
		return "The job's executor cannot be checked: " + job.imageProblem + ", so ddtest cannot tell whether its image has the Bash and the curl or wget the Datadog orb needs, and does not validate this job's setup. ddtest reads a docker image written in the configuration; tell the user."
	case job.shell != "" && shellProgram(job.shell) != "bash":
		return "The job runs its steps with " + job.shell + ", but the Datadog orb's step needs Bash and only Bash reads the $BASH_ENV it exports through. Run the job with the default shell or /bin/bash."
	case imageWithoutBash(job.image):
		return "The job image " + job.image + " has no Bash, so CircleCI runs its steps with /bin/sh: the Datadog orb's step cannot run and $BASH_ENV, which carries its exports, is never read. " + fallbackInstead("the run step that runs the tests")
	case !curl && imageWithoutDownloader(job.image):
		return "The job image " + job.image + " has neither curl nor wget, which the Datadog orb needs to download the installer, so the job would fail. " + fallbackInstead("the run step that runs the tests")
	}
	return ""
}

// circleFallbackProblem explains why the setup without Bash or curl cannot
// set up the run step it runs in: it needs a POSIX shell, and the key from
// the project settings. It runs in the step of the tests, so a condition on
// the step applies to both.
func circleFallbackProblem(job *circleJob) string {
	switch {
	case job.keyProblem:
		return "The job's configuration sets DD_API_KEY in an environment mapping; never commit the key, and CircleCI sets such values as written: remove it and store DD_API_KEY in the CircleCI project settings or a context."
	case strings.Contains(job.imageProblem, "Windows"):
		return "The job " + job.imageProblem + ", but the " + fallbackSetupName + " needs a POSIX shell. Run the tests on a Linux executor."
	case job.shell != "" && !slices.Contains([]string{"bash", "sh", "dash", "ash"}, shellProgram(job.shell)):
		return "The job runs its steps with " + job.shell + ", but the " + fallbackSetupName + " needs a POSIX shell. Run the job with the default shell."
	}
	return ""
}

// shellProgram is the program a shell setting runs, such as bash for
// /bin/bash -eo pipefail.
func shellProgram(shell string) string {
	fields := strings.Fields(shell)
	if len(fields) == 0 {
		return ""
	}
	return fields[0][strings.LastIndex(fields[0], "/")+1:]
}

// circleShellDialect is how what CircleCI steps append to $BASH_ENV reads.
var circleShellDialect = ciShellDialect{label: "CircleCI $BASH_ENV", projectVariable: "CIRCLE_WORKING_DIRECTORY", runnerPrefixes: []string{"CIRCLE_", "CI"}}

// circleBashEnv matches a $BASH_ENV redirection target.
var circleBashEnv = regexp.MustCompile(`^"?\$\{?BASH_ENV\}?"?$`)

// circleFollowBashEnv records what a run step appends to $BASH_ENV with
// echo, as in echo 'export NAME=value' >> "$BASH_ENV", into the state later
// steps start from, also when the step runs other commands too (joined by
// newlines, ; or &&). consumed reports a step that only does that, so it runs
// nothing later steps must replay; followed is false when the step touches
// $BASH_ENV in a way ddtest cannot follow, such as writing text it cannot
// evaluate or that runs commands in every later step.
func circleFollowBashEnv(state *ciShellState, command string, known map[string]string, reads map[string]string) (consumed, followed bool) {
	if !strings.Contains(command, "BASH_ENV") {
		return false, true
	}
	file, ok := parseCIShell(command)
	if !ok || len(file.Stmts) == 0 {
		return false, false
	}
	var leaves []*syntax.Stmt
	var flatten func(*syntax.Stmt)
	flatten = func(stmt *syntax.Stmt) {
		if binary, ok := stmt.Cmd.(*syntax.BinaryCmd); ok && binary.Op == syntax.AndStmt && len(stmt.Redirs) == 0 && !stmt.Negated && !stmt.Background {
			flatten(binary.X)
			flatten(binary.Y)
			return
		}
		leaves = append(leaves, stmt)
	}
	for _, stmt := range file.Stmts {
		flatten(stmt)
	}
	var appended []string
	values := map[string]string{}
	others := false
	for _, stmt := range leaves {
		call, isCall := stmt.Cmd.(*syntax.CallExpr)
		writes := len(stmt.Redirs) == 1 && stmt.Redirs[0].Op == syntax.AppOut && circleBashEnv.MatchString(shellText(stmt.Redirs[0].Word))
		if !writes {
			text := shellText(stmt)
			if !strings.Contains(text, "BASH_ENV") {
				others = true
				continue
			}
			// Loading it again changes nothing later steps see.
			if isCall && len(call.Args) == 2 && len(stmt.Redirs) == 0 && (call.Args[0].Lit() == "source" || call.Args[0].Lit() == ".") && circleBashEnv.MatchString(shellText(call.Args[1])) {
				others = true
				continue
			}
			return false, false
		}
		if !isCall || stmt.Negated || stmt.Background || len(call.Assigns) > 0 || len(call.Args) < 2 || call.Args[0].Lit() != "echo" {
			return false, false
		}
		var words []string
		for _, word := range call.Args[1:] {
			text, ok := circleEchoWord(word, mergeEnvironment(known, state.references), values)
			if !ok {
				return false, false
			}
			words = append(words, text)
		}
		appended = append(appended, strings.Join(words, " "))
	}
	for _, text := range appended {
		file, ok := parseCIShell(text)
		if !ok {
			return false, false
		}
		for _, stmt := range file.Stmts {
			if !circleStateOnly(stmt) {
				return false, false
			}
		}
	}
	// Every appended statement only changes state. Bash evaluates it again
	// when each later step starts: reads records what each variable it reads
	// was here, so a step that sets it differently can be told apart.
	for _, text := range appended {
		file, _ := parseCIShell(text)
		visible := mergeEnvironment(mergeEnvironment(mergeEnvironment(known, state.env), state.references), values)
		syntax.Walk(file, func(node syntax.Node) bool {
			if parameter, ok := node.(*syntax.ParamExp); ok && reads != nil && !strings.HasPrefix(parameter.Param.Value, "__ddtest_echo_") {
				reads[parameter.Param.Value] = visible[parameter.Param.Value]
			}
			return true
		})
		for _, stmt := range file.Stmts {
			state.statement(stmt, mergeEnvironment(mergeEnvironment(mergeEnvironment(known, state.env), state.references), values))
		}
	}
	return !others, true
}

// circleStateOnly reports a statement that only exports or assigns
// variables, possibly behind a test on their values.
func circleStateOnly(stmt *syntax.Stmt) bool {
	if stmt.Background || stmt.Negated || stmt.Coprocess || len(stmt.Redirs) > 0 {
		return false
	}
	switch command := stmt.Cmd.(type) {
	case *syntax.DeclClause:
		_, ok := declarationAssignments(command)
		return ok && command.Variant.Value == "export"
	case *syntax.CallExpr:
		return len(command.Args) == 0
	case *syntax.IfClause:
		for clause := command; clause != nil; clause = clause.Else {
			for _, inner := range clause.Then {
				if !circleStateOnly(inner) {
					return false
				}
			}
		}
		return true
	}
	return false
}

// circleEchoWord is the text echo writes for one word. A variable it
// expands is written as a reference to a placeholder holding its value, so
// the appended text parses as the shell text it is; values receives the
// placeholders. Unknown variables stay references, which later steps
// expand.
func circleEchoWord(word *syntax.Word, known, values map[string]string) (string, bool) {
	var text strings.Builder
	var parts func([]syntax.WordPart, bool) bool
	parts = func(items []syntax.WordPart, quoted bool) bool {
		for _, part := range items {
			switch part := part.(type) {
			case *syntax.Lit:
				value := part.Value
				if quoted {
					value = strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\$`, `$`, "\\`", "`").Replace(value)
				} else {
					value = strings.ReplaceAll(value, `\`, "")
				}
				text.WriteString(value)
			case *syntax.SglQuoted:
				text.WriteString(part.Value)
			case *syntax.DblQuoted:
				if !parts(part.Parts, true) {
					return false
				}
			case *syntax.ParamExp:
				if part.Index != nil || part.Slice != nil || part.Repl != nil || !ciEmptyDefault(part.Exp) || part.Excl || part.Length {
					return false
				}
				name := part.Param.Value
				value, ok := known[name]
				if !ok {
					text.WriteString("${" + name + "}")
					continue
				}
				placeholder := "__ddtest_echo_" + strconv.Itoa(len(values))
				values[placeholder] = value
				text.WriteString("${" + placeholder + "}")
			default:
				return false
			}
		}
		return true
	}
	if !parts(word.Parts, false) {
		return "", false
	}
	return text.String(), true
}

// setupInput names an orb parameter: js-tracer-version is
// js_tracer_version.
func (circleCI) setupInput(name string) string {
	return strings.ReplaceAll(name, "-", "_")
}

func (circleCI) setupName() string { return "Datadog Test Optimization orb" }

func (c circleCI) setupProblem(setup ciSetup, tracerInput string, exact func(string) bool, example, site string) string {
	if setup.fallback {
		return fallbackSetupProblem(setup, tracerInput, exact, example, site)
	}
	if setup.Problem != "" {
		return setup.Problem
	}
	if !setup.Supported {
		return "The Datadog orb " + setup.Reference + " is not a supported release; declare " + circleSetupReference + " (or an exact 2.x.y release)."
	}
	tracer, set := setup.Inputs[tracerInput]
	if !set || strings.TrimSpace(tracer) == "" {
		return "The Datadog orb step sets no " + c.setupInput(tracerInput) + ", so it installs the default of whichever orb release runs; set an exact version such as " + example + "."
	}
	if !exact(tracer) {
		return "The Datadog orb step's " + c.setupInput(tracerInput) + " " + fmt.Sprintf("%q", tracer) + " is not an exact release; set an exact version such as " + example + "."
	}
	configured := setup.Inputs["site"]
	if configured == "" {
		configured = defaultDatadogSite
	}
	if site != "" && configured != site {
		return "The Datadog orb step reports to " + configured + ", but the selected Datadog site is " + site + "; set site: " + site + " on the step."
	}
	return ""
}

// circleMissingKey explains what happens to a job without DD_API_KEY: the
// orb's step fails, and with it the job.
const circleMissingKey = "Without it the Datadog orb step fails, which fails the job: that includes builds that don't receive the project's environment variables, such as forked pull requests unless \"Pass secrets to builds from forked pull requests\" is enabled, and jobs a restricted context does not reach (other branches or security groups)."

func (circleCI) apiKeyAction(bool) string {
	return "Add DD_API_KEY as an environment variable in the CircleCI project settings (Project Settings > Environment Variables), or in a context every test job uses. " + circleMissingKey
}

// circleQuote single-quotes text for the shell.
func circleQuote(text string) string {
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

// circlePersist is a run step that appends command to $BASH_ENV, so every
// later step of the job runs it first.
func circlePersist(command string) string {
	return "echo " + circleQuote(command) + ` >> "$BASH_ENV"`
}

// The orb's step runs in its own shell and exports through $BASH_ENV.
func (circleCI) setupTerms() ciSetupTerms {
	return ciSetupTerms{
		Installer:   "orb",
		SecretStore: "the CircleCI project settings (Project Settings > Environment Variables) or a context every test job uses",
		Entry:       "the orb step",
		SetupEntry:  "the Datadog orb step",
		Later:       "later steps of the job",
		Variables:   "the job's environment",
		Persist: func(command string) string {
			return "a later step that appends it to $BASH_ENV, such as " + circlePersist(command)
		},
		PersistEntry: func(command string) string {
			return "- run: " + strconvQuoteYAML(circlePersist(command))
		},
		MatrixExclusion: "with the workflow matrix's exclude",
		SharedMatrix:    "a workflow matrix shares the job's steps",
		ImageGuard: func(template, image, command string) string {
			if !circleReads(template) {
				return ""
			}
			return "- when:\n    condition:\n      equal: [ " + strconv.Quote(image) + ", " + strconv.Quote(template) + " ]\n    steps:\n      - run: " + strconvQuoteYAML(command)
		},
	}
}

// strconvQuoteYAML writes text as a YAML scalar: plain when it reads back
// as itself, otherwise double-quoted.
func strconvQuoteYAML(text string) string {
	var node yaml.Node
	if err := yaml.Unmarshal([]byte("value: "+text), &node); err == nil && len(node.Content) == 1 {
		value := gitLabMembers(node.Content[0])["value"]
		if value != nil && value.Kind == yaml.ScalarNode && value.Tag == "!!str" && value.Value == text && !strings.ContainsAny(text, "#\n") {
			return text
		}
	}
	return strconv.Quote(text)
}

// circleSetupStep is the orb step for request, as list entries indented by
// indent with parameters nested nested columns deeper than the step's name,
// under alias: the autoinstrument step, then a step appending the
// commands that must follow it to $BASH_ENV.
func circleSetupStep(request ciSetupRequest, alias, indent string, nested int) string {
	child := "  " + strings.Repeat(" ", max(nested, 1))
	lines := []string{"- " + alias + "/autoinstrument:", child + "languages: " + request.Language, child + "site: " + request.Site}
	if request.TracerInput != "" {
		lines = append(lines, child+(circleCI{}).setupInput(request.TracerInput)+": "+strconvQuoteYAML(request.TracerVersion))
	}
	if len(request.After) > 0 {
		lines = append(lines, "- run:", child+"name: Configure later steps for Datadog Test Optimization", child+"command: |")
		for _, command := range request.After {
			lines = append(lines, child+"  "+circlePersist(command))
		}
	}
	return indent + strings.Join(lines, "\n"+indent) + "\n"
}

func (c circleCI) setupInstructions(request ciSetupRequest) string {
	var text strings.Builder
	text.WriteString("Set up Datadog Test Optimization in CircleCI with Datadog's Test Optimization orb (" + circleSetupReference + "), whose autoinstrument step installs the tracer and exports its configuration to the later steps of the job through $BASH_ENV:\n\n")
	text.WriteString("1. Ask the user to add DD_API_KEY as an environment variable in the CircleCI project settings (Project Settings > Environment Variables), or in a context every test job uses. Never write the key into the repository or the configuration. " + circleMissingKey + "\n")
	text.WriteString("2. Declare the orb in .circleci/config.yml, keeping the orbs already declared (an existing declaration of " + circleSetupOrb + " must use @2 or an exact 2.x.y release). CircleCI accepts orbs only in version 2.1: change version: 2 to version: 2.1, which reads the rest of a version 2 configuration the same way:\n\n```yaml\norbs:\n  " + circleSetupAlias + ": " + circleSetupReference + "\n```\n\n")
	text.WriteString("3. In every CircleCI job that runs the tests listed above, add this step immediately before the first test step, after checkout, dependency installation and any step that prepares the tests. Keep every existing step, parameter, environment and workflow unchanged; where a reusable command supplies the test step, add it there only when every job using that command runs these tests.\n\n```yaml\n")
	text.WriteString(circleSetupStep(request, circleSetupAlias, "", 2))
	text.WriteString("```\n")
	text.WriteString("\nThe step needs Bash and curl or wget in the job's image: CircleCI runs steps with /bin/sh in images without Bash (Alpine variants, BusyBox, distroless), where $BASH_ENV is never read, and official -slim images have neither curl nor wget. Jobs whose image lacks them get the " + fallbackSetupName + " instead, as their own instructions show; never change a job's image or executor.\n")
	text.WriteString("\n4. Set the environment and working directory the tests depend on before the step. After it, extend the variables it exports instead of replacing them: appended to $BASH_ENV, or inline before the test command; a later step's environment: does not apply to those variables, because $BASH_ENV overrides it.\n")
	text.WriteString(circleSharedSetupInstructions(request, "5", circleSetupStep(request, circleSetupAlias, "            ", 2), false))
	for _, note := range request.Notes {
		text.WriteString("\n- " + strings.ReplaceAll(note, "\n", "\n  "))
	}
	return strings.TrimSpace(text.String())
}

// circleOrbAlias is the alias the Datadog orb is declared under in config,
// or the alias an edit declares it under; declared reports an existing
// declaration, supported whether it is a release ddtest validates.
func circleOrbAlias(config *circleConfig) (alias string, declared, supported bool) {
	for _, name := range slices.Sorted(maps.Keys(config.orbs)) {
		if orb := config.orbs[name]; orb.path == circleSetupOrb {
			return name, true, circleSetupVersion.MatchString(orb.version)
		}
	}
	alias = circleSetupAlias
	for {
		if _, taken := config.orbs[alias]; !taken {
			return alias, false, false
		}
		alias = "datadog-" + alias
	}
}
