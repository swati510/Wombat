package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ramsterr/Wombat/internal/config"
	"github.com/ramsterr/Wombat/internal/llm"
)

// cmdLogin signs in to a provider that has an interactive login. Only GitHub
// Copilot does today.
//
//	wombat login copilot [--host acme.ghe.com]
func cmdLogin(args []string) error {
	name, host := "copilot", ""
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--host" && i+1 < len(args):
			host = args[i+1]
			i++
		case strings.HasPrefix(a, "--host="):
			host = strings.TrimPrefix(a, "--host=")
		case !strings.HasPrefix(a, "-"):
			name = a
		default:
			return fmt.Errorf("unknown flag %q", a)
		}
	}
	cfg := mustConfig()
	pc := cfg.Providers[name]
	if pc == nil {
		if preset, ok := config.PresetByName(name); ok {
			pc = &config.Provider{Kind: preset.Kind, BaseURL: preset.Base}
		}
	}
	if pc == nil || pc.Kind != "copilot" {
		return fmt.Errorf("%s has no interactive login; set its API key with `wombat setup`", name)
	}
	if host == "" {
		host = pc.Host
	}
	token, err := copilotDeviceLogin(context.Background(), host, func(dc *llm.DeviceCode) {
		fmt.Printf("open %s and enter the code %s\n", bold(dc.VerificationURI), bold(dc.UserCode))
		fmt.Println(dim("waiting for GitHub…"))
	})
	if err != nil {
		return err
	}
	if err := saveCopilotLogin(cfg, name, host, token); err != nil {
		return err
	}
	fmt.Println(green("signed in to GitHub Copilot") + dim(" — saved to "+config.Path()))
	reportCopilotModels(cfg, name, nil)
	return nil
}

func copilotDeviceLogin(ctx context.Context, host string, show func(*llm.DeviceCode)) (string, error) {
	startCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	dc, err := llm.StartCopilotLogin(startCtx, host)
	cancel()
	if err != nil {
		return "", err
	}
	show(dc)
	waitCtx, cancel := context.WithTimeout(ctx, 16*time.Minute)
	defer cancel()
	return llm.FinishCopilotLogin(waitCtx, host, dc)
}

// saveCopilotLogin stores the GitHub token on the provider. It does not change
// the active provider; setup and the TUI do that themselves.
func saveCopilotLogin(cfg *config.Config, name, host, token string) error {
	pc := cfg.Providers[name]
	if pc == nil {
		pc = &config.Provider{Kind: "copilot", BaseURL: llm.CopilotBase}
		if cfg.Providers == nil {
			cfg.Providers = map[string]*config.Provider{}
		}
		cfg.Providers[name] = pc
	}
	pc.APIKey = token
	if h := config.GitHubHost(host); h != "github.com" {
		pc.Host = h
	}
	return cfg.Save()
}

func reportCopilotModels(cfg *config.Config, name string, w io.Writer) {
	pc := cfg.Providers[name]
	prov, err := llm.New(name, pc, cfg.APIKey(name, pc))
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	models, err := prov.ListModels(ctx)
	if err != nil {
		fmt.Println(yellow("signed in, but Copilot did not answer: " + err.Error()))
		fmt.Println(dim("check that this GitHub account has an active Copilot subscription"))
		return
	}
	fmt.Println(dim(fmt.Sprintf("%d Copilot models available — `wombat models %s` lists them", len(models), name)))
}

// selectCopilotKey offers a GitHub login Wombat already found, otherwise
// signs in with the device flow. A discovered token is not saved, so it keeps
// following gh, the editor plugin or the environment.
func selectCopilotKey(name string, in *bufio.Reader) string {
	if token, source := config.GitHubTokenSource(""); token != "" {
		fmt.Printf("found a GitHub login from %s — use it? [%s] (n signs in with the browser): ", source, bold("Y"))
		if ans := strings.ToLower(readLine(in)); ans == "" || ans == "y" || ans == "yes" {
			return ""
		}
	}
	token, err := copilotDeviceLogin(context.Background(), "", func(dc *llm.DeviceCode) {
		fmt.Printf("sign in to GitHub: open %s and enter the code %s\n", bold(dc.VerificationURI), bold(dc.UserCode))
		fmt.Println(dim("waiting for GitHub…"))
	})
	if err != nil {
		fmt.Println(yellow("GitHub sign-in failed: " + err.Error()))
		fmt.Print("paste a GitHub token instead (enter to skip): ")
		return readLine(in)
	}
	fmt.Println(green("signed in to GitHub"))
	return token
}
