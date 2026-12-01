package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// CopilotClientID is the GitHub OAuth app Copilot editor integrations sign in
// with. Tokens issued to it can be exchanged for Copilot API tokens, which is
// what lets any Copilot subscriber (Individual, Business or Enterprise) sign
// in from Wombat without a separate app registration.
const CopilotClientID = "Iv1.b507a08c87ecfe98"

// copilotEditorPluginVersion is sent with the token exchange, which rejects
// requests that do not look like an editor integration.
const copilotEditorPluginVersion = "copilot-chat/0.26.7"

// GitHubWebBase and GitHubAPIBase map a GitHub host to its web and REST API
// roots: github.com uses api.github.com, a GHE.com tenant uses api.<host>.
// githubWebBaseFor is swapped in tests to point the device flow at a fake.
var githubWebBaseFor = GitHubWebBase

func GitHubWebBase(host string) string {
	return "https://" + normHost(host)
}

func GitHubAPIBase(host string) string {
	return "https://api." + normHost(host)
}

func normHost(host string) string {
	host = strings.TrimSpace(host)
	host = strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
	host = strings.TrimRight(host, "/")
	if host == "" {
		return "github.com"
	}
	return strings.ToLower(host)
}

// DeviceCode is a pending GitHub device sign-in.
type DeviceCode struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

// copilotPollFloor is the shortest wait between device-flow polls.
var copilotPollFloor = time.Second

var copilotAuthHTTP = &http.Client{Timeout: 30 * time.Second}

// StartCopilotLogin begins GitHub's device flow. Show the user code and
// verification URI, then call FinishCopilotLogin.
func StartCopilotLogin(ctx context.Context, host string) (*DeviceCode, error) {
	form := url.Values{"client_id": {CopilotClientID}, "scope": {"read:user"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, githubWebBaseFor(host)+"/login/device/code", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", UserAgent)
	resp, err := copilotAuthHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError("github", resp)
	}
	var dc DeviceCode
	if err := json.NewDecoder(resp.Body).Decode(&dc); err != nil {
		return nil, err
	}
	if dc.DeviceCode == "" || dc.UserCode == "" {
		return nil, errors.New("github: device flow returned no code")
	}
	if dc.Interval <= 0 {
		dc.Interval = 5
	}
	return &dc, nil
}

// FinishCopilotLogin polls until the user approves the device code and
// returns the GitHub OAuth token.
func FinishCopilotLogin(ctx context.Context, host string, dc *DeviceCode) (string, error) {
	interval := time.Duration(dc.Interval) * time.Second
	if interval < copilotPollFloor {
		interval = copilotPollFloor
	}
	deadline := time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second)
	if dc.ExpiresIn <= 0 {
		deadline = time.Now().Add(15 * time.Minute)
	}
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(interval):
		}
		if time.Now().After(deadline) {
			return "", errors.New("github sign-in code expired; start again")
		}
		form := url.Values{
			"client_id":   {CopilotClientID},
			"device_code": {dc.DeviceCode},
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, githubWebBaseFor(host)+"/login/oauth/access_token", strings.NewReader(form.Encode()))
		if err != nil {
			return "", err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("User-Agent", UserAgent)
		resp, err := copilotAuthHTTP.Do(req)
		if err != nil {
			continue
		}
		var out struct {
			AccessToken string `json:"access_token"`
			Error       string `json:"error"`
			Description string `json:"error_description"`
			Interval    int    `json:"interval"`
		}
		err = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if err != nil {
			continue
		}
		switch out.Error {
		case "":
			if out.AccessToken != "" {
				return out.AccessToken, nil
			}
		case "authorization_pending":
		case "slow_down":
			if out.Interval > 0 {
				interval = time.Duration(out.Interval) * time.Second
			} else {
				interval += 5 * time.Second
			}
		case "expired_token":
			return "", errors.New("github sign-in code expired; start again")
		case "access_denied":
			return "", errors.New("github sign-in was cancelled")
		default:
			return "", fmt.Errorf("github sign-in failed: %s %s", out.Error, out.Description)
		}
	}
}

// copilotSession is what an API call needs: the bearer token and the API host
// assigned to the account.
type copilotSession struct {
	token   string
	base    string
	refresh time.Time
}

// exchangeCopilotToken trades a GitHub OAuth token for a short-lived Copilot
// API token. It works for tokens issued to Copilot editor apps; other tokens
// (the GitHub CLI's, fine-grained PATs) get 401/403/404 and are used directly.
func exchangeCopilotToken(ctx context.Context, apiBase, githubToken string) (*copilotSession, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+"/copilot_internal/v2/token", nil)
	if err != nil {
		return nil, 0, err
	}
	setGitHubHeaders(req, githubToken)
	resp, err := copilotAuthHTTP.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, statusError("copilot", resp)
	}
	var out struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
		RefreshIn int64  `json:"refresh_in"`
		Endpoints struct {
			API string `json:"api"`
		} `json:"endpoints"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, resp.StatusCode, err
	}
	if out.Token == "" {
		return nil, resp.StatusCode, errors.New("copilot: token exchange returned no token")
	}
	refresh := time.Now().Add(25 * time.Minute)
	if out.RefreshIn > 0 {
		refresh = time.Now().Add(time.Duration(out.RefreshIn) * time.Second)
	} else if out.ExpiresAt > 0 {
		refresh = time.Unix(out.ExpiresAt, 0).Add(-2 * time.Minute)
	}
	return &copilotSession{token: out.Token, base: out.Endpoints.API, refresh: refresh}, resp.StatusCode, nil
}

// copilotUserAPI asks GitHub which Copilot API host serves this account.
// Individual, Business and Enterprise seats are each served from their own
// host; the shared api.githubcopilot.com is the fallback.
func copilotUserAPI(ctx context.Context, apiBase, githubToken string) (string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+"/copilot_internal/user", nil)
	if err != nil {
		return "", 0, err
	}
	setGitHubHeaders(req, githubToken)
	resp, err := copilotAuthHTTP.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, statusError("copilot", resp)
	}
	var out struct {
		Endpoints struct {
			API string `json:"api"`
		} `json:"endpoints"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", resp.StatusCode, err
	}
	return out.Endpoints.API, resp.StatusCode, nil
}

func setGitHubHeaders(req *http.Request, token string) {
	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Editor-Version", "vscode/1.99.0")
	req.Header.Set("Editor-Plugin-Version", copilotEditorPluginVersion)
}
