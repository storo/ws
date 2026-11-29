// Package run executes shell commands portably (sh on Unix, cmd on Windows).
package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

type Result struct {
	Command  string
	Dir      string
	ExitCode int
	Output   string // combined stdout+stderr
	Stdout   string
	Duration time.Duration
	TimedOut bool
	Err      error // non-nil when the process could not run or timed out
}

func (r Result) OK() bool { return r.Err == nil && r.ExitCode == 0 }

type Opts struct {
	Dir string
	Env map[string]string
	// AgentEnv strips credentials and the parent agent session from the inherited
	// environment (see AgentEnviron). Every coding-agent process ws launches uses it.
	AgentEnv bool
	// ProjectEnv is AgentEnv without the coding agent's own model credentials: for project code
	// (setup, checks, verify, fuzzers, servers) which never needs them. Only the agent and the
	// judge get ANTHROPIC_* (AgentEnv).
	ProjectEnv bool
	// EnvFilter, if set, filters the inherited environment before Env is applied.
	EnvFilter func([]string) []string
	Stdin     io.Reader
	Timeout   time.Duration
	// Tee, if set, also receives combined output while the command runs.
	Tee io.Writer
}

// ShellCommand builds the platform shell invocation for a command line: `sh -c` on Unix,
// `cmd.exe /d /s /c "line"` on Windows (or $WS_SHELL -c, e.g. Git Bash, on either).
func ShellCommand(ctx context.Context, line string) *exec.Cmd {
	if sh := os.Getenv("WS_SHELL"); sh != "" {
		return exec.CommandContext(ctx, sh, "-c", line)
	}
	return platformShell(ctx, line)
}

// Shell runs a command line through the platform shell.
func Shell(line string, o Opts) Result {
	ctx := context.Background()
	var cancel context.CancelFunc
	if o.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, o.Timeout)
		defer cancel()
	}
	cmd := ShellCommand(ctx, line)
	configure(cmd)
	return execute(ctx, cmd, line, o)
}

// noHooks disables repository git hooks and fsmonitor for every git command ws runs: a hook
// planted in a repo's .git must never execute inside ws, which may hold credentials.
var noHooks = []string{"-c", "core.hooksPath=" + filepath.Join(os.TempDir(), "ws-no-git-hooks"), "-c", "core.fsmonitor=false"}

// gitNetwork are the subcommands that talk to a remote and so need the git auth configuration.
var gitNetwork = map[string]bool{"fetch": true, "push": true, "clone": true, "ls-remote": true}

// gitSecret are credentials git itself never needs. Repository config of an untrusted project
// (filter.*.clean/smudge, diff.external, core.sshCommand, credential.helper) can execute commands
// inside any git call ws makes there, so those commands must not inherit the approval key or the
// model API keys.
var gitSecret = regexp.MustCompile(`(?i)(APPROVAL_KEY|API_KEY|SECRET|PASSWORD|^ANTHROPIC_|^CLAUDE_CODE_OAUTH_TOKEN$|^CLAUDECODE$)`)

// gitLocalEnviron is for commands that do not touch a remote: no credentials at all.
func gitLocalEnviron(env []string) []string {
	var out []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if gitIdentity.MatchString(k) || (!agentDrop.MatchString(k) && !gitSecret.MatchString(k)) {
			out = append(out, kv)
		}
	}
	return out
}

// gitNetworkEnviron keeps the git auth configuration (GIT_CONFIG_*, GH_TOKEN) but not the secrets
// git never needs.
func gitNetworkEnviron(env []string) []string {
	var out []string
	hasSSH := false
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if k == "GIT_SSH_COMMAND" || k == "GIT_SSH" {
			hasSSH = true
		}
		if !gitSecret.MatchString(k) {
			out = append(out, kv)
		}
	}
	if !hasSSH {
		// GIT_SSH_COMMAND outranks core.sshCommand: a project's own .git/config cannot swap the
		// ssh program that receives ws's git credentials.
		out = append(out, "GIT_SSH_COMMAND=ssh")
	}
	return out
}

// GHEnviron is the environment for gh: its token, but not the approval key or model credentials.
func GHEnviron(env []string) []string { return gitNetworkEnviron(env) }

// Git runs git with repository hooks and external diff drivers disabled, and with the
// environment reduced to what the subcommand needs.
func Git(o Opts, args ...string) Result {
	sub := ""
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			sub = a
			break
		}
	}
	if o.EnvFilter == nil && !o.AgentEnv {
		if gitNetwork[sub] {
			o.EnvFilter = gitNetworkEnviron
		} else {
			o.EnvFilter = gitLocalEnviron
		}
	}
	return Exec(o, "git", append(append([]string{}, noHooks...), args...)...)
}

// Exec runs a program with arguments, without a shell.
func Exec(o Opts, name string, args ...string) Result {
	ctx := context.Background()
	var cancel context.CancelFunc
	if o.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, o.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	configure(cmd)
	return execute(ctx, cmd, name+" "+strings.Join(args, " "), o)
}

func execute(ctx context.Context, cmd *exec.Cmd, line string, o Opts) Result {
	cmd.Dir = o.Dir
	if o.AgentEnv {
		cmd.Env = mergeInto(AgentEnviron(os.Environ()), o.Env)
	} else if o.ProjectEnv {
		cmd.Env = mergeInto(ProjectEnviron(os.Environ()), o.Env)
	} else if o.EnvFilter != nil {
		cmd.Env = mergeInto(o.EnvFilter(os.Environ()), o.Env)
	} else {
		cmd.Env = MergeEnv(o.Env)
	}
	cmd.Stdin = o.Stdin
	// stdout and stderr are copied by two goroutines: every shared sink must be locked,
	// otherwise bytes.Buffer.ReadFrom races with Write and silently drops output.
	var combined, stdout bytes.Buffer
	var mu sync.Mutex
	var sink io.Writer = &combined
	if o.Tee != nil {
		sink = io.MultiWriter(&combined, o.Tee)
	}
	cmd.Stdout = &lockedWriter{mu: &mu, w: io.MultiWriter(sink, &stdout)}
	cmd.Stderr = &lockedWriter{mu: &mu, w: sink}
	cmd.WaitDelay = 5 * time.Second
	start := time.Now()
	err := cmd.Run()
	mu.Lock()
	res := Result{Command: line, Dir: o.Dir, Output: combined.String(), Stdout: stdout.String(), Duration: time.Since(start)}
	mu.Unlock()
	if ctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		res.ExitCode = -1
		res.Err = fmt.Errorf("timeout tras %s", o.Timeout)
		return res
	}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		res.ExitCode = exitErr.ExitCode()
	default:
		res.ExitCode = -1
		res.Err = err
	}
	return res
}

// lockedWriter serializes writes and hides io.ReaderFrom so copies go through Write.
type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// agentKeep are variables a coding agent needs even though they look like credentials:
// its own model access and Claude Code provider configuration.
var agentKeep = regexp.MustCompile(`(?i)^(ANTHROPIC_[A-Z0-9_]*|CLAUDE_CODE_USE_[A-Z0-9_]*|CLAUDE_CODE_OAUTH_TOKEN|CLAUDE_CONFIG_DIR|AWS_REGION|AWS_PROFILE|CLOUD_ML_REGION|ANTHROPIC_VERTEX_PROJECT_ID)$`)

// agentDrop are credentials (push/merge tokens, git credential config) and parent-session
// markers. Removing CLAUDECODE also lets a nested `claude -p` start instead of refusing or
// hanging when /judge runs inside a Claude Code session.
var agentDrop = regexp.MustCompile(`(?i)(TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL|PRIVATE_KEY|API_KEY|ACCESS_KEY|APPROVAL_KEY|PAT($|_|[0-9])|JWT|AUTH|COOKIE|KEY|PASS|^DOCKER_CONFIG$|^GIT_CONFIG_|^GIT_ASKPASS$|^SSH_AUTH_SOCK$|^GH_|^GITHUB_|^CLAUDECODE$|^CLAUDE_CODE_ENTRYPOINT$|^CLAUDE_CODE_SSE_PORT$|^CLAUDE_CODE_SESSION)`)

// gitIdentity is the commit author/committer identity: not a credential, though "AUTHOR"
// contains "AUTH". GIT_CONFIG_GLOBAL stays dropped (a config file can hold credentials).
var gitIdentity = regexp.MustCompile(`^GIT_(AUTHOR|COMMITTER)_(NAME|EMAIL|DATE)$`)

// AgentEnviron filters an environment for a coding agent: no merge/push credentials, no
// git credential config, no parent agent-session markers.
func AgentEnviron(env []string) []string {
	var out []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if agentKeep.MatchString(k) || gitIdentity.MatchString(k) || !agentDrop.MatchString(k) {
			out = append(out, kv)
		}
	}
	return out
}

// ProjectEnviron is AgentEnviron minus the variables an agent keeps for its own model access.
func ProjectEnviron(env []string) []string {
	var out []string
	for _, kv := range AgentEnviron(env) {
		k, _, _ := strings.Cut(kv, "=")
		if !agentKeep.MatchString(k) {
			out = append(out, kv)
		}
	}
	return out
}

// ProjectMergeEnv is the project environment overridden by extra.
func ProjectMergeEnv(extra map[string]string) []string {
	return mergeInto(ProjectEnviron(os.Environ()), extra)
}

// AgentMergeEnv is the filtered environment (AgentEnviron) overridden by extra.
func AgentMergeEnv(extra map[string]string) []string {
	return mergeInto(AgentEnviron(os.Environ()), extra)
}

// MergeEnv returns os.Environ() overridden by extra.
func MergeEnv(extra map[string]string) []string {
	return mergeInto(os.Environ(), extra)
}

func mergeInto(env []string, extra map[string]string) []string {
	env = append([]string{}, env...)
	if len(extra) == 0 {
		return env
	}
	idx := map[string]int{}
	for i, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok {
			idx[strings.ToUpper(k)] = i
		}
	}
	for k, v := range extra {
		if i, ok := idx[strings.ToUpper(k)]; ok {
			env[i] = k + "=" + v
		} else {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// Tail returns the last n lines of s.
func Tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n")
	}
	return fmt.Sprintf("… (%d líneas omitidas)\n%s", len(lines)-n, strings.Join(lines[len(lines)-n:], "\n"))
}

// ParseTimeout parses a duration with a fallback.
func ParseTimeout(s string, def time.Duration) time.Duration {
	if s == "" {
		return def
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return def
	}
	return d
}
