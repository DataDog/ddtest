package selection

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/kballard/go-shellquote"

	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/testoptimization"
)

// commandRunner collects commands that run their tests through a repository's own runner: the runner lists the
// test environments it prepares and the command each runs, and prepares the environment itself when collection runs
// ddtest's worker there in place of the command. A runner for another platform joins by implementing it and
// adding itself to commandRunners.
type commandRunner interface {
	// resolve returns the invocation reference names, from the runner's listing.
	resolve(ctx context.Context, reference RunnerReference) (runnerInvocation, error)
	// collect collects the invocation inside its environment, and reports the values the command's environment
	// gives the named variables.
	collect(ctx context.Context, invocation runnerInvocation, framework, pluginGroup string, variables []string) (runnerCollection, error)
}

// commandRunners are the repository runners collection supports, by platform.
var commandRunners = map[string]func() commandRunner{
	"python": func() commandRunner { return newPythonRunner() },
}

// runnerInvocation is a test command of a runner environment.
type runnerInvocation struct {
	Reference RunnerReference
	// Command is the command line the runner runs, with the job's arguments in place.
	Command string
	// Argv is Command's words.
	Argv []string
	// RuntimeVersion is the runtime version the runner declares for the environment.
	RuntimeVersion string
}

// runnerCollection is what the worker found inside the runner's environment.
type runnerCollection struct {
	Tests []testoptimization.Test
	// RuntimeTags are the runtime tags of the interpreter the command runs, as the worker measured them.
	RuntimeTags map[string]string
	Packages    platform.CommandPackages
	// Variables are the requested variables of the command's environment, as the runner set them.
	Variables map[string]string
}

// runner returns the repository runner of the selector's platform. The selector keeps it, so a runner can list its
// environments once for the commands that share an environment.
func (s *Selector) runner() (commandRunner, error) {
	if s.commandRunner != nil {
		return s.commandRunner, nil
	}
	newRunner, ok := commandRunners[s.platform.Name()]
	if !ok {
		return nil, fmt.Errorf("collection supports no repository runner for platform %q", s.platform.Name())
	}
	s.commandRunner = newRunner()
	return s.commandRunner, nil
}

// runnerVersionMatches reports whether a measured runtime version is the version a runner declares, such as 3.12
// for 3.12.9.
func runnerVersionMatches(measured, declared string) bool {
	return measured != "" && (measured == declared || strings.HasPrefix(measured, declared+"."))
}

// shellSyntax are the characters that, unquoted, make a runner's command line more than one command, or let the shell
// change the words it runs. Inside double quotes, the shell still expands $ and `.
const (
	shellSyntax       = ";&|<>`$(){}*?[]~!#\n"
	doubleQuoteSyntax = "$`"
)

// commandWords splits a runner's command line into the words of the one command it runs. ok is false when the line
// is a shell program instead, which collection can't take as one command. Quoted characters are literal.
func commandWords(command string) ([]string, bool) {
	var quote rune
	escaped := false
	for _, c := range command {
		switch {
		case escaped:
			escaped = false
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
		case quote == '"':
			if c == '"' {
				quote = 0
			} else if c == '\\' {
				escaped = true
			} else if strings.ContainsRune(doubleQuoteSyntax, c) {
				return nil, false
			}
		case c == '\\':
			escaped = true
		case c == '\'' || c == '"':
			quote = c
		case strings.ContainsRune(shellSyntax, c):
			return nil, false
		}
	}
	words, err := shellquote.Split(command)
	if err != nil || len(words) == 0 {
		return nil, false
	}
	return words, true
}

// cappedOutput keeps the first limit bytes written to it. It has no ReadFrom, so a command's output reaches it only
// through Write.
type cappedOutput struct {
	buffer    bytes.Buffer
	limit     int
	truncated bool
}

func (o *cappedOutput) Write(data []byte) (int, error) {
	n := len(data)
	if remaining := o.limit - o.buffer.Len(); len(data) > remaining {
		data = data[:remaining]
		o.truncated = true
	}
	_, _ = o.buffer.Write(data)
	return n, nil
}

func (o *cappedOutput) Bytes() []byte  { return o.buffer.Bytes() }
func (o *cappedOutput) String() string { return o.buffer.String() }
