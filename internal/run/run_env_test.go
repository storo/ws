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

func TestProjectEnvironStripsCommonCredentialNames(t *testing.T) {
	var in []string
	gone := []string{"KEY", "APIKEY", "MYPAT", "GITLAB_PAT", "PAT", "CI_JOB_JWT", "JWT", "DOCKER_AUTH_CONFIG", "NPM_CONFIG__AUTH",
		"DB_PASS", "DB_PASS_1", "OPENAI_KEY", "SOME_KEY_ID", "SESSION_COOKIE", "GPG_PASSPHRASE", "PASSPHRASE", "KEYFILE", "KEYRING", "KEYS", "KEY1", "PAT_VALUE", "PAT1", "HELLO_PAT_X", "ANTHROPIC_API_KEY", "ANTHROPIC_FOO", "WS_APPROVAL_KEY"}
	for _, k := range gone {
		in = append(in, k+"=sekret")
	}
	in = append(in, "PATH=/bin", "HOME=/h", "GOPATH=/go", "LANG=C", "TERM=x", "GIT_AUTHOR_NAME=a", "GIT_COMMITTER_EMAIL=c@x")
	got := strings.Join(ProjectEnviron(in), "\n")
	for _, k := range gone {
		if strings.Contains(got, k+"=") {
			t.Errorf("project env still contains %s", k)
		}
	}
	if strings.Contains(strings.Join(gitLocalEnviron([]string{"GIT_AUTHOR_NAME=a"}), ""), "GIT_AUTHOR_NAME") == false {
		t.Error("ws's own git commits lost the author identity")
	}
	for _, kept := range []string{"PATH=/bin", "HOME=/h", "GOPATH=/go", "LANG=C", "TERM=x", "GIT_AUTHOR_NAME=a", "GIT_COMMITTER_EMAIL=c@x"} {
		if !strings.Contains(got, kept) {
			t.Errorf("project env lost %s", kept)
		}
	}
}
