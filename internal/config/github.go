package config

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

var (
	ghTokenOnce sync.Once
	ghToken     string
)

// GitHubToken finds a GitHub token for the Copilot provider: the token
// Copilot CLI reads, then the usual GitHub environment variables, then the
// token the GitHub CLI is logged in with. The gh lookup runs once per process.
func GitHubToken() string {
	for _, env := range []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			return v
		}
	}
	ghTokenOnce.Do(func() {
		if os.Getenv("WOMBAT_NO_GH_TOKEN") != "" {
			return
		}
		path, err := exec.LookPath("gh")
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, path, "auth", "token").Output()
		if err == nil {
			ghToken = strings.TrimSpace(string(out))
		}
	})
	return ghToken
}
