package run

import (
	"strings"
	"testing"
)

func TestAgentEnvironStripsCredentials(t *testing.T) {
	in := []string{
		"PATH=/bin", "HOME=/home/u", "GH_TOKEN=s3cr3t", "GITHUB_TOKEN=x", "WS_REPOS_TOKEN=y",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url.https://x-access-token:t@github.com/.insteadOf",
		"GIT_ASKPASS=/x", "SSH_AUTH_SOCK=/s", "NPM_TOKEN=n", "AWS_SECRET_ACCESS_KEY=a", "MY_PASSWORD=p",
		"CLAUDECODE=1", "CLAUDE_CODE_ENTRYPOINT=cli",
		"ANTHROPIC_API_KEY=keep", "CLAUDE_CODE_USE_BEDROCK=1", "CLAUDE_CODE_OAUTH_TOKEN=keep2", "GOPATH=/go",
	}
	got := strings.Join(AgentEnviron(in), "\n")
	for _, gone := range []string{"s3cr3t", "GITHUB_TOKEN", "WS_REPOS_TOKEN", "GIT_CONFIG_", "GIT_ASKPASS", "SSH_AUTH_SOCK", "NPM_TOKEN", "AWS_SECRET", "MY_PASSWORD", "CLAUDECODE=", "CLAUDE_CODE_ENTRYPOINT"} {
		if strings.Contains(got, gone) {
			t.Errorf("agent env still contains %s", gone)
		}
	}
	for _, kept := range []string{"PATH=/bin", "HOME=/home/u", "ANTHROPIC_API_KEY=keep", "CLAUDE_CODE_USE_BEDROCK=1", "CLAUDE_CODE_OAUTH_TOKEN=keep2", "GOPATH=/go"} {
		if !strings.Contains(got, kept) {
			t.Errorf("agent env lost %s", kept)
		}
	}
}
