package onboard

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/kballard/go-shellquote"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// Resolve only declared scalar environment values and simple parameter reads.
// Never evaluate a command substitution or inherit the evaluator's environment.
func resolveVariantStep(workflow ciWorkflow, job runtimeJob, step runtimeStep, row map[string]any, frameworks ...string) (_ runtimeStep, _ map[string]string, err error) {
	// Findings name values in the provider's own syntax.
	defer func() { err = displayCIError(err) }()
	// An action's environment is not inherited by subsequent run steps. Keep
	// opaque actions outside local validation; do not demand their CI secrets.
	cypressAction := len(frameworks) > 0 && frameworks[0] == "cypress" && strings.HasPrefix(strings.ToLower(step.Uses), "cypress-io/github-action@")
	// An action a language reads as a command, such as a Gradle action's
	// arguments input, runs with the workflow's, job's and step's env.
	commandAction := false
	if len(frameworks) > 0 {
		reader, ok := discoveryLanguageFor(frameworks[0]).(ciCommandActionReader)
		commandAction = ok && reader.commandAction(step)
	}
	if step.Run == "" && step.Uses != "" && step.ResolutionError == "" && !cypressAction && !commandAction {
		return step, nil, nil
	}
	step.Run, err = interpolateMatrix(step.Run, row)
	if err != nil {
		return step, nil, err
	}
	step.Run, step.OmittedOptions, step.WithoutCIValues = withoutCIOnlyOptions(step.Run, step.OmittedOptions, step.WithoutCIValues)
	// GitHub evaluates expressions before the shell runs, even inside single
	// quotes. Anything left after matrix substitution cannot be reproduced.
	if expression := workflowExpression.FindString(step.Run); expression != "" {
		return step, nil, fmt.Errorf("unresolved CI workflow expression requires review: %s", expression)
	}
	if directory := stepDirectory(workflow, job, step); strings.Contains(directory, "${{") {
		step.WorkingDirectory, err = interpolateMatrix(directory, row)
		if err != nil {
			return step, nil, err
		}
	}
	if step.Shell == "" && job.Defaults.Run.Shell == "" && workflow.Defaults.Run.Shell == "" {
		step.Shell = runnerDefaultShell(job, row)
	}
	step.rowRunner = matrixRowRunner(job, row)

	if len(frameworks) > 0 && frameworks[0] == "webdriverio" {
		step.WorkingDirectory, err = runtimeValue(stepDirectory(workflow, job, step), row)
		if err != nil {
			return step, nil, err
		}
	}
	if len(frameworks) > 0 && frameworks[0] == "cypress" && strings.HasPrefix(strings.ToLower(step.Uses), "cypress-io/github-action@") {
		step.With = maps.Clone(step.With)
		for key, value := range step.With {
			if !slices.Contains(cypressResolvedInputs, key) {
				continue
			}
			resolved, e := runtimeValue(value, row)
			if e != nil {
				return step, nil, e
			}
			step.With[key] = resolved
		}
	}
	// Only Bash conditions with fully known operands may remove an inactive
	// branch. Leave opaque shell control flow and all other shells unchanged.
	shell := workflow.Defaults.Run.Shell
	for _, candidate := range []string{job.Defaults.Run.Shell, step.Shell} {
		if candidate != "" {
			shell = candidate
		}
	}
	shellWords, _ := shellquote.Split(shell)
	if supportedCIShell(shell) && (shell == "" || len(shellWords) > 0 && shellWords[0] == "bash") {
		step.Run = resolveStaticShellBranches(step.Run)
	}
	env := map[string]string{}
	for _, layer := range []map[string]string{workflow.Env, job.Env, step.Env} {
		maps.Copy(env, layer)
	}
	// A value only CI knows, as a secret, a CI context such as github.ref, a
	// step output or a variable the provider predefines, is left out of local
	// runs and named in the report: both paired runs miss it alike, so
	// comparing them stays sound. As for a variable ciOnlyValue leaves out
	// below, it still requires review when the test can be affected: when it
	// controls the shell, the runtime, the tools or the tracer, or when the
	// step's command line expands it, which the expansion check below finds
	// unresolved once the value is left out. A value ciOnlyValue describes
	// reaches it only because something reads it, so it requires review too.
	withoutCIValue := func(key string, err error) error {
		if ciControlVariable(key) || ciOnlyValue(env[key]) != "" {
			return fmt.Errorf("CI environment variable %s requires review: %w", key, err)
		}
		step.WithoutCIValues = append(step.WithoutCIValues, key)
		delete(env, key)
		return nil
	}
	for _, key := range slices.Sorted(maps.Keys(env)) {
		value := env[key]
		// A variable the CI script sets only on some paths, or a path in the
		// CI checkout, which local runs do not share, matters only to what
		// reads it: validation runs without it unless the command line
		// expands it or it controls the runtime, the tools or the tracer. A
		// value that reads it stays unresolved below, as its marker remains.
		if reason := ciOnlyValue(value); reason != "" && !shellReads(step.Run, key) && !ciControlVariable(key) {
			step.LeftOut = append(step.LeftOut, key+" ("+reason+")")
			delete(env, key)
			continue
		}
		if err := unresolvedCIError(value); err != nil && !strings.HasPrefix(key, "DD_") {
			// Only a value the provider says CI defines is left out: what the
			// job's own commands or build logic compute is its setup.
			if !unresolvedCIProvided(value) {
				return step, nil, fmt.Errorf("CI environment variable %s requires review: %w", key, err)
			}
			if err := withoutCIValue(key, err); err != nil {
				return step, nil, err
			}
			continue
		}
		if len(frameworks) > 0 {
			if language := discoveryLanguageFor(frameworks[0]); language != nil {
				rewritten, handled, err := language.variantValue(workflow, job, step, row, key, value)
				if err != nil {
					return step, nil, err
				}
				if handled {
					value = rewritten
				}
			}
		}
		// Local Cypress validation disables Cloud recording and uses the
		// evaluator's private binary cache. Never resolve or forward CI keys
		// and runner-specific cache paths for these managed settings.
		if len(frameworks) > 0 && frameworks[0] == "cypress" &&
			slices.Contains([]string{"CYPRESS_RECORD_KEY", "CYPRESS_CLOUD_TOKEN", "CYPRESS_RECORD", "CYPRESS_PARALLEL", "CYPRESS_CACHE_FOLDER"}, key) {
			delete(env, key)
			continue
		}
		// A remote browser grid's credentials are CI secrets that never exist
		// locally. The step still runs in CI under the tracer; local validation
		// reports it instead of demanding the secret.
		if len(frameworks) > 0 && frameworks[0] == "webdriverio" {
			if provider := remoteGridSecret(key, value); provider != "" {
				step.RemoteGrid = provider
				delete(env, key)
				continue
			}
		}
		if len(frameworks) > 0 && frameworks[0] == "vitest" && strings.HasPrefix(key, "DD_TEST_OPTIMIZATION_RUNNER_") {
			if _, ok := VitestRunnerEnvironmentFlag(key); !ok {
				return step, nil, fmt.Errorf("CI ddtest runner setting requires explicit command-based validation; not forwarded or silently dropped: %s", key)
			}
			resolved, err := runtimeValue(value, row)
			if err != nil {
				return step, nil, err
			}
			env[key] = resolved
			continue
		}

		if key == "PATH" || key == "NODE_PATH" {
			return step, nil, fmt.Errorf("CI environment overrides executable/module selection: %s", key)
		}
		cucumber := len(frameworks) > 0 && frameworks[0] == "cucumber"
		if key == "NODE_OPTIONS" || (cucumber && key == "DD_CUCUMBER_NODE_OPTIONS") {
			var modules []string
			if cucumber {
				modules = []string{"@istanbuljs/esm-loader-hook"}
			}
			ordinary, err := resolveNodeOptions(value, row, conditionEnvironment(workflow, job, step, row), modules...)
			if err != nil && len(frameworks) > 0 && frameworks[0] == "cypress" {
				ordinary, err = cypressLocalNodeOptions(value, workflow, job, step, row)
			}
			if err != nil {
				return step, nil, err
			}
			// An explicit empty value must override the caller's Node options.
			env[key] = ordinary
			continue
		}
		applicationCoverage := len(frameworks) > 0 && frameworks[0] == "cypress" && key == "DD_TEST_COVERAGE"
		kept := len(frameworks) > 0 && discoveryLanguageFor(frameworks[0]) != nil && discoveryLanguageFor(frameworks[0]).keepsCISetting(key)
		// Other DD_* settings configure CI's agent, intake or session, which local
		// validation replaces. Plugin settings change test behavior and are kept.
		if strings.HasPrefix(key, "DD_") && !applicationCoverage && !kept && !TracerPluginSetting(key) {
			delete(env, key)
			continue
		}
		// A setup for several languages, run in the job's shell, exports each
		// tracer's options for later commands; another language's export only
		// instruments that language, and holds values only CI knows. The job's
		// own options in the variable are kept.
		if len(frameworks) > 0 {
			if exported, ok := otherLanguageSetupExport(discoveryLanguageFor(frameworks[0]), key); ok && strings.Contains(value, exported) {
				value = strings.TrimSpace(strings.ReplaceAll(value, exported, ""))
				if value == "" {
					delete(env, key)
					continue
				}
			}
		}
		resolved, err := runtimeValue(value, row)
		// A matrix expression inside a value, as suite-${{ matrix.suite }},
		// takes the row's value before the value counts as CI-only.
		if err != nil && row != nil {
			if interpolated, interpolationErr := interpolateMatrix(value, row); interpolationErr == nil && interpolated != value {
				resolved, err = runtimeValue(interpolated, row)
			}
		}
		if err != nil && len(frameworks) > 0 && frameworks[0] == "cypress" {
			// Local comparison installs its own tracer and uses the same app
			// coverage flag in both modes. CI installation/preload conditions
			// are checked separately; action paths must never become local env.
			known := conditionEnvironment(workflow, job, step, row)
			known["DD_TRACE_PACKAGE"], known["DD_TRACE_ESM_IMPORT"] = actionPreload, "\x00DD_ACTION_IMPORT\x00"
			resolved, err = bootstrapOptions(value, row, known)
			if err == nil && strings.ContainsRune(resolved, 0) {
				return step, nil, fmt.Errorf("CI environment variable %s requires review: cypress application environment forwards a CI-only action path", key)
			}
		}

		if err != nil {
			if err := withoutCIValue(key, err); err != nil {
				return step, nil, err
			}
			continue
		}
		env[key] = resolved
	}
	if len(env) == 0 {
		env = nil
	}
	// Options whose values only CI provides and never select tests, as a
	// Maven settings file, are left out.
	run, omitted, without := omitCIOnlyOptions(step.Run, func(name string) bool { _, known := env[name]; return !known })
	step.Run, step.OmittedOptions = run, append(step.OmittedOptions, omitted...)
	for _, option := range without {
		if !slices.Contains(step.WithoutCIValues, option) {
			step.WithoutCIValues = append(step.WithoutCIValues, option)
		}
	}
	if len(env) == 0 || !strings.Contains(step.Run, "$") {
		return step, env, nil
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(step.Run), "")
	if err != nil {
		return step, env, nil
	}
	var expansionErr error
	syntax.Walk(file, func(node syntax.Node) bool {
		if word, ok := node.(*syntax.Word); ok {
			if unquotedGlob(word) {
				expansionErr = fmt.Errorf("unquoted shell pathname expansion requires review")
			}
			if len(word.Parts) > 0 {
				if literal, ok := word.Parts[0].(*syntax.Lit); ok && strings.HasPrefix(literal.Value, "~") {
					expansionErr = fmt.Errorf("shell tilde expansion requires review")
				}
			}
		}
		if parameter, ok := node.(*syntax.ParamExp); ok && !keptRuntimeRead(parameter) {
			value, exists := env[parameter.Param.Value]
			if !exists || parameter.Index != nil || parameter.Slice != nil || parameter.Repl != nil || parameter.Exp != nil || parameter.Excl || parameter.Length || strings.ContainsAny(value, "\n*?[") {
				expansionErr = fmt.Errorf("CI parameter %s requires explicit environment review", parameter.Param.Value)
			}
		}
		switch node.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst, *syntax.ArithmExp:
			expansionErr = fmt.Errorf("dynamic CI shell setup requires review")
		}
		return true
	})
	if expansionErr != nil {
		return step, env, expansionErr
	}
	pairs := []string{}
	for key, value := range env {
		pairs = append(pairs, key+"="+value)
	}
	var commands []string
	var visit func(*syntax.Stmt) bool
	visit = func(stmt *syntax.Stmt) bool {
		// Output filters after a command keep their literal text.
		if head, filters, ok := outputPipeline(stmt); ok {
			if !visit(head) || len(commands) == 0 {
				return false
			}
			commands[len(commands)-1] += " | " + filters
			return true
		}
		if len(stmt.Redirs) > 0 || stmt.Background || stmt.Negated || stmt.Coprocess {
			return false
		}
		if binary, ok := stmt.Cmd.(*syntax.BinaryCmd); ok {
			return binary.Op == syntax.AndStmt && visit(binary.X) && visit(binary.Y)
		}
		// A literal export sets the environment of the commands after it,
		// which the language's resolver reads.
		if declaration, ok := stmt.Cmd.(*syntax.DeclClause); ok {
			if declaration.Variant.Value != "export" || len(declaration.Assigns) > 0 {
				return false
			}
			for _, assign := range declaration.Args {
				if assign.Name == nil || assign.Naked || assign.Value == nil || assign.Index != nil || assign.Array != nil || assign.Value.Lit() == "" && len(assign.Value.Parts) > 0 {
					return false
				}
			}
			commands = append(commands, shellText(declaration))
			return true
		}
		call, ok := stmt.Cmd.(*syntax.CallExpr)
		if !ok || len(call.Assigns) > 0 || len(call.Args) == 0 {
			return false
		}
		var words []string
		for _, arg := range call.Args {
			// A read of a runtime variable, such as the options validation
			// sets itself, stays as written for the language's resolver.
			if readsKeptRuntimeVariable(arg) {
				words = append(words, "\x00"+shellText(arg))
				continue
			}
			fields, err := expand.Fields(&expand.Config{Env: expand.ListEnviron(pairs...)}, arg)
			if err != nil {
				return false
			}
			words = append(words, fields...)
		}
		commands = append(commands, joinKeptWords(words))
		return true
	}
	var statements []string
	for _, stmt := range file.Stmts {
		commands = nil
		if !visit(stmt) {
			return step, env, fmt.Errorf("CI shell control flow requires review")
		}
		statements = append(statements, strings.Join(commands, " && "))
	}
	// Independent statements must stay independent. Replacing ; or a newline
	// with && changes whether later tests run after a failed preparation.
	step.Run = strings.Join(statements, "\n")
	return step, env, nil
}

// ciOnlyValue says why a variable's CI value has no local equivalent that
// validation may use: the script sets it only on some paths, or it is a path
// in the CI checkout. It is "" for any other value.
func ciOnlyValue(value string) string {
	if _, conditional := conditionalCIStatement(value); conditional {
		return "set only on some paths of the CI script, under conditions ddtest cannot decide"
	}
	if strings.Contains(value, ciProjectDirectory) && unresolvedCIError(value) == nil && strings.Count(value, "${{") == strings.Count(value, ciProjectDirectory) {
		return "a path in the CI checkout, " + displayCIText(value)
	}
	return ""
}

// shellReads reports whether a shell command expands the variable name, or
// may: a command ddtest cannot parse reads every variable.
func shellReads(command, name string) bool {
	file, ok := parseCIShell(command)
	if !ok {
		return true
	}
	reads := false
	syntax.Walk(file, func(node syntax.Node) bool {
		if parameter, ok := node.(*syntax.ParamExp); ok && parameter.Param != nil && parameter.Param.Value == name {
			reads = true
		}
		return !reads
	})
	return reads
}

func localPreparation(root, directory string, words []string) (BuildCommand, bool) {
	if len(words) == 0 {
		return BuildCommand{}, false
	}
	var kind PreparationKind
	if len(words) >= 4 && words[0] == "pnpm" && words[1] == "add" && (words[2] == "-D" || words[2] == "--save-dev") {
		for _, dependency := range words[3:] {
			name, version, ok := strings.Cut(dependency, "@")
			if strings.HasPrefix(dependency, "@") {
				name, version, ok = strings.Cut(dependency[1:], "@")
				name = "@" + name
			}
			if !ok || name == "" || version == "" || strings.ContainsAny(dependency, "$` :\\\n*?[") || strings.HasPrefix(name, "-") || strings.Contains(version, "/") {
				return BuildCommand{}, false
			}
		}
		kind = "dependencies"
	}
	if npmDependencyPreparation(words) {
		kind = PreparationDependencies
	}
	if len(words) == 4 && words[0] == "sed" && strings.HasPrefix(words[1], "-i") && !strings.ContainsAny(words[1], "/\\") {
		script := strings.TrimPrefix(words[2], "1")
		if literalSedSubstitution(script) && filepath.IsLocal(words[3]) && !strings.HasPrefix(words[3], "-") && !strings.ContainsAny(words[3], "$`\n:") {
			kind = "patch"
		}
	}
	// cp SOURCE TARGET between literal repository files, such as a config
	// created from its example, is replayed in the configuration copy.
	if len(words) == 3 && words[0] == "cp" && literalRepositoryPath(words[1]) && literalRepositoryPath(words[2]) {
		if info, ok := repositoryFile(root, directory, words[1]); ok && info.Mode().IsRegular() {
			kind = PreparationPatch
		}
	}
	if kind == "" {
		return BuildCommand{}, false
	}
	relative := repositoryPath(root, directory)
	return BuildCommand{Directory: filepath.ToSlash(relative), Command: shellquote.Join(words...), Kind: kind}, true
}

// Recognize pnpm's bounded build-script selector while keeping the original
// command so its ordering, prebuild and postbuild behavior are replayed intact.
func orchestratedBuild(root, directory, script string, scripts map[string]string, stack []string, remaining *scriptBudget, frameworks ...string) bool {
	commands, err := staticCommands(script)
	if err != nil {
		return false
	}
	selected := false
	for _, words := range commands {
		if len(words) != 3 || words[0] != "pnpm" || words[1] != "run" {
			return false
		}
		name := words[2]
		if name == "prebuild" || name == "postbuild" {
			if scripts[name] == "" {
				return false
			}
			continue
		}
		if len(name) < 3 || name[0] != '/' || name[len(name)-1] != '/' || scripts[name] != "" {
			return false
		}
		pattern, err := regexp.Compile(name[1 : len(name)-1])
		if err != nil {
			return false
		}
		count := 0
		for candidate, body := range scripts {
			if !pattern.MatchString(candidate) {
				continue
			}
			if !strings.HasPrefix(candidate, "build:") {
				return false
			}
			resolution := resolveJestSequence(root, directory, body, stack, remaining, frameworks...)
			if resolution.Matched || resolution.Reason != "" || len(resolution.Builds) == 0 {
				return false
			}
			count++
		}
		if count == 0 {
			return false
		}
		selected = true
	}
	return selected
}

// EqualPreparation compares executable preparation, including its step-local environment.
func EqualPreparation(a, b BuildCommand) bool {
	return a.Kind == b.Kind && a.Directory == b.Directory && a.Command == b.Command && maps.Equal(a.Environment, b.Environment)
}

var npmDependencyName = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*$`)
var npmPinnedDependency = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*@[0-9]+\.[0-9]+\.[0-9]+$`)

// Record literal matrix dependency variants as reviewed preparation. They run
// only in isolated per-configuration workspaces; never mutate the source tree.
func npmDependencyPreparation(words []string) bool {
	if len(words) < 3 || words[0] != "npm" || (!slices.Contains(words, "--save-dev") && !slices.Contains(words, "-D")) || !slices.Contains([]string{"install", "i", "rm", "remove", "uninstall"}, words[1]) {
		return false
	}
	args := words[2:]
	for len(args) > 0 && slices.Contains([]string{"--silent", "--save-dev", "-D"}, args[0]) {
		args = args[1:]
	}
	if len(args) == 0 {
		return false
	}
	for _, arg := range args {
		if words[1] == "install" || words[1] == "i" {
			if !npmPinnedDependency.MatchString(arg) {
				return false
			}
		} else if !npmDependencyName.MatchString(arg) {
			return false
		}
	}
	return true
}

// TracerPluginSetting reports whether a DD_* variable selects which tracer
// integrations load, such as disabling a plugin that conflicts with the
// project. These are customer behavior, not intake or session configuration.
func TracerPluginSetting(key string) bool {
	switch key {
	case "DD_TRACE_DISABLED_INSTRUMENTATIONS", "DD_TRACE_DISABLED_PLUGINS":
		return true
	}
	name, ok := strings.CutPrefix(key, "DD_TRACE_")
	plugin, enabled := strings.CutSuffix(name, "_ENABLED")
	// DD_TRACE_ENABLED itself switches the whole tracer; local runs control it.
	return ok && enabled && plugin != ""
}

// ciControlVariable reports a variable whose CI value decides how the shell,
// the runtime, the build and test tools or the tracer run, so a local run
// without it would validate something else: PATH, HOME, the locale and time
// zone, the startup files and settings Bash and sh read (BASH_ENV, ENV,
// SHELLOPTS, CDPATH, IFS), the dynamic linker's variables, Datadog settings,
// and the variables a language's runtime, caches and tools read. A
// credential under a tool's prefix, as NODE_AUTH_TOKEN, only authenticates
// the tool to a registry or service and is not one.
func ciControlVariable(key string) bool {
	if ciRunnerExported(key, nil) || slices.Contains([]string{"BASH_ENV", "ENV", "SHELLOPTS", "CDPATH", "IFS"}, key) || strings.HasPrefix(key, "LD_") || strings.HasPrefix(key, "DYLD_") {
		return true
	}
	return slices.ContainsFunc(discoveryLanguages, func(language discoveryLanguage) bool {
		return language.runtimeVariable(key) || language.cacheVariable(key) || language.toolVariable(key) && !credentialName.MatchString(key)
	})
}

// credentialName is a variable name that ends with a credential, as in
// NODE_AUTH_TOKEN, SONAR_LOGIN_PASSWORD or NPM_AUTH. A name that only
// contains one, such as AUTH_MODE or PASSWORD_POLICY, is a setting.
// jvmOptionPrefix ends text that passes a JVM option's value next, as
// -Dsonar.token= or -Pgpg.passphrase=", with the option's property.
var jvmOptionPrefix = regexp.MustCompile(`(?:^|[\s"'=])(-[DP]([\w.-]+))=["']?$`)

// ciOnlyOption reports whether a value ddtest cannot resolve that follows
// text is one a JVM option passes only to a plugin that runs no tests (see
// ciOnlyProperty), as -Dgpg.passphrase= before a Jenkins interpolation; option
// is the flag, as -Dgpg.passphrase. Such a value selects no tests, so
// validation runs with it empty (see omitCIOnlyOptions).
func ciOnlyOption(text string) (option string, ok bool) {
	match := jvmOptionPrefix.FindStringSubmatch(text)
	if match == nil {
		return "", false
	}
	return match[1], ciOnlyProperty(match[1])
}

// ciOnlyProperty reports a JVM option, as -Dgpg.passphrase or
// -Psigning.password, of a plugin that runs no tests: GPG signing (gpg.*),
// Gradle's signing plugin (signing.*) or the Sonar scanner (sonar.*, as
// -Dsonar.host.url). A credential the tests read, as -Ddb.password, or any
// other property still requires review, whatever its or its value's name.
func ciOnlyProperty(option string) bool {
	property, ok := strings.CutPrefix(option, "-D")
	if !ok {
		property, ok = strings.CutPrefix(option, "-P")
	}
	return ok && slices.ContainsFunc(ciOnlyPlugins, func(prefix string) bool { return strings.HasPrefix(property, prefix) })
}

// ciOnlyPlugins prefix the properties of the plugins ciOnlyProperty names.
var ciOnlyPlugins = []string{"gpg.", "signing.", "sonar."}

// ciExpressionVariable stands for the CI expression it numbers while
// omitCIOnlyOptions reads a command line, which does not parse them.
const ciExpressionVariable = "DDTEST_CI_EXPRESSION_"

// withoutCIOnlyOptions leaves out of run the CI-only options whose values are
// CI expressions, as -Dgpg.passphrase=${{ secrets.GPG }} or
// -s ${{ secrets.SETTINGS }} (see omitCIOnlyOptions), adding the removed
// Maven settings options to omitted and the emptied JVM options to without,
// the values validation runs without.
func withoutCIOnlyOptions(run string, omitted, without []string) (string, []string, []string) {
	expressions := workflowExpression.FindAllString(run, -1)
	if len(expressions) == 0 {
		return run, omitted, without
	}
	index := 0
	placeholders := workflowExpression.ReplaceAllStringFunc(run, func(string) string {
		index++
		return "${" + ciExpressionVariable + strconv.Itoa(index-1) + "}"
	})
	text, removed, emptied := omitCIOnlyOptions(placeholders, func(name string) bool { return strings.HasPrefix(name, ciExpressionVariable) })
	if len(removed)+len(emptied) == 0 {
		return run, omitted, without
	}
	restore := func(text string) string {
		for i, expression := range expressions {
			text = strings.ReplaceAll(text, "${"+ciExpressionVariable+strconv.Itoa(i)+"}", expression)
		}
		return text
	}
	for _, option := range removed {
		omitted = append(omitted, restore(option))
	}
	for _, option := range emptied {
		if !slices.Contains(without, option) {
			without = append(without, option)
		}
	}
	return restore(text), omitted, without
}

var credentialName = regexp.MustCompile(`(?i)(?:^|_)(?:TOKEN|SECRET|PASSWORD|PASSWD|PASSPHRASE|API_?KEY|ACCESS_?KEY|SECRET_?KEY|PRIVATE_?KEY|CREDENTIALS?|AUTH)$`)

// remoteGridProviders maps credential variable prefixes to remote browser
// grids whose sessions run outside the local machine.
var remoteGridProviders = []struct{ prefix, name string }{
	{"SAUCE_", "Sauce Labs"},
	{"BROWSERSTACK_", "BrowserStack"},
	{"LT_", "LambdaTest"},
	{"LAMBDATEST_", "LambdaTest"},
	{"TESTINGBOT_", "TestingBot"},
}

// secretReference is a value that is exactly one GitHub secret or the job's
// token.
var secretReference = regexp.MustCompile(`^\$\{\{\s*(?:secrets\.[A-Za-z_][A-Za-z0-9_]*|github\.token)\s*\}\}$`)

// remoteGridSecret returns the remote browser grid a CI variable authenticates
// to, when its value is only a secret reference, or "".
func remoteGridSecret(key, value string) string {
	if !secretReference.MatchString(strings.TrimSpace(value)) {
		return ""
	}
	for _, provider := range remoteGridProviders {
		if strings.HasPrefix(key, provider.prefix) {
			return provider.name
		}
	}
	return ""
}

// literalRepositoryPath is a relative path without shell syntax or options.
func literalRepositoryPath(path string) bool {
	return path != "" && filepath.IsLocal(path) && !strings.HasPrefix(path, "-") && !strings.ContainsAny(path, "$`*?[]{}~\n:")
}

// keptRuntimeRead reports a plain read ($NAME) of a variable the Datadog
// installer exports for a language, such as its runtime options: local
// validation sets those itself, so the read stays for the language to
// interpret.
func keptRuntimeRead(parameter *syntax.ParamExp) bool {
	if parameter.Index != nil || parameter.Slice != nil || parameter.Repl != nil || parameter.Exp != nil || parameter.Excl || parameter.Length {
		return false
	}
	return slices.ContainsFunc(discoveryLanguages, func(language discoveryLanguage) bool {
		exported, _ := language.setupShellExports(map[string]string{})
		_, ok := exported[parameter.Param.Value]
		return ok
	})
}

// otherLanguageSetupExport is what the Datadog installer exports into key
// for a language other than current, without the job's own value.
func otherLanguageSetupExport(current discoveryLanguage, key string) (string, bool) {
	for _, language := range discoveryLanguages {
		if current != nil && language.name() == current.name() {
			continue
		}
		exported, _ := language.setupShellExports(map[string]string{})
		if value, ok := exported[key]; ok && value != "" {
			return value, true
		}
		// A setup that changes key only where the job already set it, as
		// Python's installer puts its tracer path before the job's
		// PYTHONPATH, adds what surrounds the job's value.
		exported, _ = language.setupShellExports(map[string]string{key: setupExportProbe})
		if before, after, found := strings.Cut(exported[key], setupExportProbe); found && strings.TrimSpace(before+after) != "" {
			return strings.TrimSpace(before + after), true
		}
	}
	return "", false
}

// setupExportProbe stands for the job's own value of a variable when
// otherLanguageSetupExport asks a setup what it adds to it.
const setupExportProbe = "\x00job\x00"

// readsKeptRuntimeVariable reports a word that reads such a variable.
func readsKeptRuntimeVariable(word *syntax.Word) bool {
	found := false
	syntax.Walk(word, func(node syntax.Node) bool {
		if parameter, ok := node.(*syntax.ParamExp); ok && keptRuntimeRead(parameter) {
			found = true
		}
		return !found
	})
	return found
}

// joinKeptWords quotes expanded words and keeps words marked as written.
func joinKeptWords(words []string) string {
	parts := make([]string, len(words))
	for i, word := range words {
		if kept, ok := strings.CutPrefix(word, "\x00"); ok {
			parts[i] = kept
			continue
		}
		parts[i] = shellquote.Join(word)
	}
	return strings.Join(parts, " ")
}
