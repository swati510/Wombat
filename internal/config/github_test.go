package config

import (
	"os"
	"path/filepath"
	"testing"
)

func clearGitHubEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN", "WOMBAT_NO_GH_TOKEN"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PATH", "") // no gh
}

func TestCopilotEditorToken(t *testing.T) {
	clearGitHubEnv(t)
	dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "github-copilot")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "apps.json"), []byte(`{"github.com:Iv1.b507a08c87ecfe98":{"user":"u","oauth_token":"ghu_app","githubAppId":"Iv1.b507a08c87ecfe98"}}`), 0o600)
	os.WriteFile(filepath.Join(dir, "hosts.json"), []byte(`{"acme.ghe.com":{"user":"u","oauth_token":"ghu_acme"}}`), 0o600)

	if got := CopilotEditorToken(""); got != "ghu_app" {
		t.Errorf("github.com token = %q", got)
	}
	if got := CopilotEditorToken("https://acme.ghe.com/"); got != "ghu_acme" {
		t.Errorf("ghe.com token = %q", got)
	}
	if got, src := GitHubTokenSource(""); got != "ghu_app" || src != "Copilot editor sign-in" {
		t.Errorf("source = %q %q", got, src)
	}
}

func TestGitHubTokenOrder(t *testing.T) {
	clearGitHubEnv(t)
	t.Setenv("GITHUB_TOKEN", "ci")
	if got, _ := GitHubTokenSource(""); got != "ci" {
		t.Errorf("GITHUB_TOKEN fallback = %q", got)
	}
	t.Setenv("GH_TOKEN", "gh")
	if got, _ := GitHubTokenSource(""); got != "gh" {
		t.Errorf("GH_TOKEN before GITHUB_TOKEN = %q", got)
	}
	t.Setenv("COPILOT_GITHUB_TOKEN", "cp")
	if got, _ := GitHubTokenSource(""); got != "cp" {
		t.Errorf("COPILOT_GITHUB_TOKEN first = %q", got)
	}
	c := Defaults()
	pc := c.Providers["copilot"]
	if pc == nil || pc.Kind != "copilot" {
		t.Fatal("copilot preset missing")
	}
	if got := c.APIKey("copilot", pc); got != "cp" {
		t.Errorf("APIKey = %q", got)
	}
	pc.APIKey = "saved"
	if got := c.APIKey("copilot", pc); got != "saved" {
		t.Errorf("saved key must win, got %q", got)
	}
}
