package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func runSearch(t *testing.T, tool Tool, dir, args string) string {
	t.Helper()
	out, err := tool.Run(context.Background(), json.RawMessage(args), &Env{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// forEachBackend runs fn with the Go fallback and, when rg is installed,
// with ripgrep too.
func forEachBackend(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	t.Run("go", func(t *testing.T) {
		rgDisabled = true
		defer func() { rgDisabled = false }()
		fn(t)
	})
	t.Run("rg", func(t *testing.T) {
		if findRg() == "" {
			t.Skip("rg not installed")
		}
		fn(t)
	})
}

func TestGrepUsesRipgrepWhenAvailable(t *testing.T) {
	if findRg() == "" {
		t.Skip("rg not installed")
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a/main.go": "package main\n// needle here\n"})
	before := rgRuns.Load()
	out := runSearch(t, &Grep{}, dir, `{"pattern":"needle"}`)
	if rgRuns.Load() == before {
		t.Fatal("rg was not invoked")
	}
	if out != "1 matches in 1 files:\na/main.go:2: // needle here" {
		t.Fatalf("output format changed: %q", out)
	}
	before = rgRuns.Load()
	out = runSearch(t, &Glob{}, dir, `{"pattern":"**/*.go"}`)
	if rgRuns.Load() == before || out != "1 files:\na/main.go" {
		t.Fatalf("glob via rg: %q", out)
	}
}

func TestGrepAndGlobHonourGitignore(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			".gitignore":       "# comment\nbuild/\n*.log\n/top.txt\ndist\n",
			"src/keep.go":      "needle\n",
			"src/debug.log":    "needle\n",
			"build/out.go":     "needle\n",
			"pkg/dist/x.go":    "needle\n",
			"top.txt":          "needle\n",
			"sub/top.txt":      "needle\n",
			"src/nested/a.log": "needle\n",
		})
		out := runSearch(t, &Grep{}, dir, `{"pattern":"needle"}`)
		for _, bad := range []string{"debug.log", "build/", "dist/", "nested/a.log", "\ntop.txt"} {
			if strings.Contains(out, bad) {
				t.Errorf("grep returned ignored path %q:\n%s", bad, out)
			}
		}
		if !strings.Contains(out, "src/keep.go:1") || !strings.Contains(out, "sub/top.txt:1") {
			t.Errorf("grep lost non-ignored files:\n%s", out)
		}
		g := runSearch(t, &Glob{}, dir, `{"pattern":"**/*"}`)
		if strings.Contains(g, ".log") || strings.Contains(g, "build/") || strings.Contains(g, "dist/") {
			t.Errorf("glob returned ignored paths:\n%s", g)
		}
	})
}

func TestGrepSkipsBinaryFiles(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"text.txt": "needle\n",
			"blob.bin": "needle\x00\x01\x02 needle\n",
		})
		out := runSearch(t, &Grep{}, dir, `{"pattern":"needle"}`)
		if strings.Contains(out, "blob.bin") || !strings.Contains(out, "text.txt:1") {
			t.Fatalf("output = %q", out)
		}
	})
}

func TestGrepIncludeFilter(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{"a.go": "needle\n", "b.md": "needle\n", "x/c.go": "needle\n"})
		out := runSearch(t, &Grep{}, dir, `{"pattern":"needle","include":"*.go"}`)
		if !strings.HasPrefix(out, "2 matches in 2 files:\n") || strings.Contains(out, "b.md") {
			t.Fatalf("output = %q", out)
		}
	})
}

func TestGrepCapsLinesAndNotes(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		dir := t.TempDir()
		var sb strings.Builder
		for i := 0; i < 350; i++ {
			fmt.Fprintf(&sb, "needle %d\n", i)
		}
		writeFiles(t, dir, map[string]string{"big.txt": sb.String()})
		out := runSearch(t, &Grep{}, dir, `{"pattern":"needle"}`)
		lines := strings.Split(out, "\n")
		// header + grepMaxLines matches + note
		if len(lines) != grepMaxLines+2 {
			t.Fatalf("got %d lines, want %d", len(lines), grepMaxLines+2)
		}
		note := lines[len(lines)-1]
		if !strings.Contains(note, "250 more matches omitted") || !strings.Contains(note, "narrow") {
			t.Fatalf("note = %q", note)
		}
		if !strings.Contains(lines[0], "capped") {
			t.Fatalf("header = %q", lines[0])
		}
	})
}

func TestGrepCapsBytes(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		dir := t.TempDir()
		long := strings.Repeat("x", 230)
		var sb strings.Builder
		for i := 0; i < 90; i++ {
			fmt.Fprintf(&sb, "needle %s\n", long)
		}
		writeFiles(t, dir, map[string]string{"wide.txt": sb.String()})
		out := runSearch(t, &Grep{}, dir, `{"pattern":"needle"}`)
		if len(out) > grepMaxBytes+512 {
			t.Fatalf("output is %d bytes, cap %d", len(out), grepMaxBytes)
		}
		if !strings.Contains(out, "more matches omitted") {
			t.Fatalf("missing omission note: ...%q", out[max(0, len(out)-200):])
		}
	})
}

func TestGlobCapsPathsAndNotes(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		dir := t.TempDir()
		files := map[string]string{}
		for i := 0; i < 320; i++ {
			files[fmt.Sprintf("d/f%03d.txt", i)] = "x"
		}
		writeFiles(t, dir, files)
		out := runSearch(t, &Glob{}, dir, `{"pattern":"**/*.txt"}`)
		lines := strings.Split(out, "\n")
		if len(lines) != globMaxPaths+2 {
			t.Fatalf("got %d lines, want %d", len(lines), globMaxPaths+2)
		}
		if !strings.HasPrefix(lines[0], "320 files (showing first 200)") {
			t.Fatalf("header = %q", lines[0])
		}
		if !strings.Contains(lines[len(lines)-1], "120 more paths omitted") {
			t.Fatalf("note = %q", lines[len(lines)-1])
		}
	})
}

func TestRgFailureFallsBackToGo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a.txt": "needle\n"})
	script := filepath.Join(t.TempDir(), "rg")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho boom >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rgOverride = script
	defer func() { rgOverride = "" }()
	before := rgRuns.Load()
	if out := runSearch(t, &Grep{}, dir, `{"pattern":"needle"}`); !strings.Contains(out, "a.txt:1") {
		t.Fatalf("grep did not fall back on rg exit 2: %q", out)
	}
	if out := runSearch(t, &Glob{}, dir, `{"pattern":"*.txt"}`); !strings.Contains(out, "a.txt") {
		t.Fatalf("glob did not fall back on rg exit 2: %q", out)
	}
	if rgRuns.Load() == before {
		t.Fatal("fake rg was never invoked")
	}
}

func TestRgExitOneMeansNoMatches(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a.txt": "needle\n"})
	script := filepath.Join(t.TempDir(), "rg")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rgOverride = script
	defer func() { rgOverride = "" }()
	if out := runSearch(t, &Grep{}, dir, `{"pattern":"needle"}`); out != "no matches for needle" {
		t.Fatalf("out = %q", out)
	}
}

func TestSimpleIgnoreRules(t *testing.T) {
	ig := parseSimpleIgnore("build/\n*.log\n/top.txt\n!keep.log\nsrc/inner\n")
	cases := []struct {
		rel   string
		isDir bool
		want  bool
	}{
		{"build", true, true},
		{"build", false, false}, // dir-only rule
		{"a/b/x.log", false, true},
		{"top.txt", false, true},
		{"sub/top.txt", false, false}, // anchored
		{"src/inner", true, false},    // inner slash: unsupported, never over-ignore
		{"main.go", false, false},
		{"keep.log", false, false},     // "!keep.log" un-ignores it
		{"sub/keep.log", false, false}, // negation applies at any depth
	}
	for _, c := range cases {
		if got := ig.ignored(c.rel, c.isDir); got != c.want {
			t.Errorf("ignored(%q, dir=%v) = %v, want %v", c.rel, c.isDir, got, c.want)
		}
	}
	if (*simpleIgnore)(nil).ignored("x", false) {
		t.Error("nil ignore must not ignore")
	}
	// A negation this parser cannot read switches the fallback filter off
	// rather than hide something git would show.
	if parseSimpleIgnore("*.log\n!logs/keep.log\n") != nil {
		t.Error("an unreadable negation must disable the filter")
	}
	// The last matching line wins, as in git.
	if !parseSimpleIgnore("!a.log\n*.log\n").ignored("a.log", false) {
		t.Error("a later rule overrides an earlier negation")
	}
}
