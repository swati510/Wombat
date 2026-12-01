package config

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

var (
	ghTokenMu sync.Mutex
	ghTokens  = map[string]string{}
)

// GitHubHost normalises a copilot provider's host; empty means github.com.
func GitHubHost(host string) string {
	host = strings.TrimSpace(host)
	host = strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
	host = strings.TrimRight(host, "/")
	if host == "" {
		return "github.com"
	}
	return strings.ToLower(host)
}

// GitHubToken finds a GitHub token the Copilot provider can use when none is
// saved in the config. See GitHubTokenSource for the search order.
func GitHubToken(host string) string {
	token, _ := GitHubTokenSource(host)
	return token
}

// GitHubTokenSource returns a discovered GitHub token and where it came from.
// It checks, in order: $COPILOT_GITHUB_TOKEN, the token a Copilot editor
// plugin (VS Code, JetBrains, Vim/Neovim) stored, $GH_TOKEN, $GITHUB_TOKEN,
// and the GitHub CLI login. Editor tokens come before the generic GitHub
// variables because those are often CI tokens without Copilot access. Set
// WOMBAT_NO_GH_TOKEN to skip the editor files and the gh lookup.
func GitHubTokenSource(host string) (token, source string) {
	host = GitHubHost(host)
	if v := strings.TrimSpace(os.Getenv("COPILOT_GITHUB_TOKEN")); v != "" {
		return v, "$COPILOT_GITHUB_TOKEN"
	}
	discover := os.Getenv("WOMBAT_NO_GH_TOKEN") == ""
	if discover {
		if v := CopilotEditorToken(host); v != "" {
			return v, "Copilot editor sign-in"
		}
	}
	for _, env := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			return v, "$" + env
		}
	}
	if !discover {
		return "", ""
	}
	if v := ghCLIToken(host); v != "" {
		return v, "GitHub CLI (gh auth token)"
	}
	return "", ""
}

// ghCLIToken asks the GitHub CLI for its token once per host per process.
func ghCLIToken(host string) string {
	ghTokenMu.Lock()
	defer ghTokenMu.Unlock()
	if v, ok := ghTokens[host]; ok {
		return v
	}
	ghTokens[host] = ""
	path, err := exec.LookPath("gh")
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "auth", "token", "--hostname", host).Output()
	if err == nil {
		ghTokens[host] = strings.TrimSpace(string(out))
	}
	return ghTokens[host]
}

// copilotConfigDirs lists where Copilot editor plugins keep their sign-in.
func copilotConfigDirs() []string {
	var dirs []string
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		dirs = append(dirs, filepath.Join(x, "github-copilot"))
	}
	if runtime.GOOS == "windows" {
		if l := os.Getenv("LOCALAPPDATA"); l != "" {
			dirs = append(dirs, filepath.Join(l, "github-copilot"))
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".config", "github-copilot"))
	}
	return dirs
}

// CopilotEditorToken returns the OAuth token a Copilot editor plugin saved for
// host, from apps.json (current plugins) or hosts.json (older ones).
func CopilotEditorToken(host string) string {
	host = GitHubHost(host)
	for _, dir := range copilotConfigDirs() {
		for _, file := range []string{"apps.json", "hosts.json"} {
			raw, err := os.ReadFile(filepath.Join(dir, file))
			if err != nil {
				continue
			}
			var entries map[string]struct {
				OAuthToken string `json:"oauth_token"`
			}
			if json.Unmarshal(raw, &entries) != nil {
				continue
			}
			for key, e := range entries {
				// apps.json keys are "host:client_id"; hosts.json keys are the host.
				h, _, _ := strings.Cut(key, ":")
				if strings.EqualFold(h, host) && e.OAuthToken != "" {
					return e.OAuthToken
				}
			}
		}
	}
	return ""
}
