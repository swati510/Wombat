package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Result-size caps for grep and glob. Output beyond these is replaced by a
// note saying how much was omitted, so the model can narrow the search
// instead of paying for hundreds of kilobytes of context.
const (
	grepMaxLines  = 100       // matching lines returned by grep
	grepMaxBytes  = 20 * 1024 // bytes of grep output returned
	grepScanLimit = 1000      // matches collected so the omitted count is meaningful
	globMaxPaths  = 200       // paths returned by glob
	globScanLimit = 5000      // paths collected by the Go fallback before it stops
	grepMaxFile   = 2 << 20   // files larger than this are not searched
)

var skipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	".venv":        true,
	"venv":         true,
	".wombat":      true,
	".ssh":         true,
	".aws":         true,
	".gnupg":       true,
}

func globToRegexp(pattern string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	i := 0
	for i < len(pattern) {
		c := pattern[i]
		switch c {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				if i+2 < len(pattern) && pattern[i+2] == '/' {
					b.WriteString("(?:.*/)?")
					i += 3
					continue
				}
				b.WriteString(".*")
				i += 2
				continue
			}
			b.WriteString("[^/]*")
		case '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
		i++
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

func matchPath(re *regexp.Regexp, pattern, rel string) bool {
	rel = filepath.ToSlash(rel)
	if !strings.Contains(pattern, "/") {
		return re.MatchString(filepath.Base(rel))
	}
	return re.MatchString(rel)
}

// walk visits every non-skipped entry under root. ig may be nil; when set,
// entries matching the root .gitignore are skipped (directories wholesale).
func walk(root string, ig *simpleIgnore, fn func(path string, d fs.DirEntry) error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if path != root {
			if d.IsDir() && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			if ig != nil {
				if rel, rerr := filepath.Rel(root, path); rerr == nil && ig.ignored(filepath.ToSlash(rel), d.IsDir()) {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
			}
		}
		return fn(path, d)
	})
}

type Glob struct{}

type globArgs struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path"`
}

func (t *Glob) Name() string  { return "glob" }
func (t *Glob) Class() string { return "read" }
func (t *Glob) Description() string {
	return "Find files by glob pattern (supports ** and *). Matches basenames when the pattern has no slash, otherwise relative paths."
}
func (t *Glob) Schema() map[string]any {
	return obj(map[string]any{
		"pattern": desc("glob pattern, e.g. **/*.go or *_test.go"),
		"path":    desc("directory to search (default: working directory)"),
	}, "pattern")
}

func (t *Glob) Run(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	a, err := decode[globArgs](raw)
	if err != nil {
		return "", fmt.Errorf("bad arguments: %w", err)
	}
	re, err := globToRegexp(a.Pattern)
	if err != nil {
		return "", fmt.Errorf("bad pattern: %w", err)
	}
	root := env.Dir
	if a.Path != "" {
		if err := env.CheckPath("read", a.Path); err != nil {
			return "", err
		}
		root, err = env.ResolvePath(a.Path)
		if err != nil {
			return "", err
		}
	}
	matches, ok := rgGlob(ctx, root, a.Pattern, re)
	capped := false
	if !ok {
		matches, capped = goGlob(root, a.Pattern, re)
	}
	sort.Strings(matches)
	if len(matches) == 0 {
		return "no files matched " + a.Pattern, nil
	}
	return formatGlob(matches, capped), nil
}

func formatGlob(matches []string, capped bool) string {
	plus := ""
	if capped {
		plus = "+"
	}
	if len(matches) <= globMaxPaths {
		return fmt.Sprintf("%d%s files:\n%s", len(matches), plus, strings.Join(matches, "\n"))
	}
	omitted := len(matches) - globMaxPaths
	return fmt.Sprintf("%d%s files (showing first %d):\n%s\n… [%d%s more paths omitted; narrow with a more specific pattern or a subdirectory path]",
		len(matches), plus, globMaxPaths, strings.Join(matches[:globMaxPaths], "\n"), omitted, plus)
}

func goGlob(root, pattern string, re *regexp.Regexp) ([]string, bool) {
	var matches []string
	capped := false
	_ = walk(root, loadSimpleIgnore(root), func(path string, d fs.DirEntry) error {
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		if matchPath(re, pattern, rel) {
			matches = append(matches, filepath.ToSlash(rel))
			if len(matches) >= globScanLimit {
				capped = true
				return filepath.SkipAll
			}
		}
		return nil
	})
	return matches, capped
}

type Grep struct{}

type grepArgs struct {
	Pattern string `json:"pattern"`
	Include string `json:"include"`
	Path    string `json:"path"`
}

func (t *Grep) Name() string  { return "grep" }
func (t *Grep) Class() string { return "read" }
func (t *Grep) Description() string {
	return "Search file contents with a regular expression. Optional include filters filenames (e.g. *.go). Returns path:line: text matches."
}
func (t *Grep) Schema() map[string]any {
	return obj(map[string]any{
		"pattern": desc("regular expression to search for"),
		"include": desc("only search files matching this glob, e.g. *.go"),
		"path":    desc("directory to search (default: working directory)"),
	}, "pattern")
}

func (t *Grep) Run(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	a, err := decode[grepArgs](raw)
	if err != nil {
		return "", fmt.Errorf("bad arguments: %w", err)
	}
	re, err := regexp.Compile(a.Pattern)
	if err != nil {
		return "", fmt.Errorf("bad regexp: %w", err)
	}
	var includeRe *regexp.Regexp
	if a.Include != "" {
		includeRe, err = globToRegexp(a.Include)
		if err != nil {
			return "", fmt.Errorf("bad include: %w", err)
		}
	}
	root := env.Dir
	if a.Path != "" {
		if err := env.CheckPath("read", a.Path); err != nil {
			return "", err
		}
		root, err = env.ResolvePath(a.Path)
		if err != nil {
			return "", err
		}
	}
	hits, capped, ok := rgGrep(ctx, root, a.Pattern, includeRe, a.Include)
	if !ok {
		hits, capped = goGrep(root, re, includeRe, a.Include)
	}
	if len(hits) == 0 {
		return "no matches for " + a.Pattern, nil
	}
	return RedactSecrets(formatGrep(hits, capped)), nil
}

type grepHit struct {
	rel  string
	line int
	text string
}

func (h grepHit) String() string { return fmt.Sprintf("%s:%d: %s", h.rel, h.line, h.text) }

func hitText(line string) string {
	text := strings.TrimSpace(strings.TrimRight(line, "\r"))
	if len(text) > 240 {
		text = text[:240] + "…"
	}
	return text
}

// formatGrep renders at most grepMaxLines / grepMaxBytes of hits and appends
// a note describing what was left out.
func formatGrep(hits []grepHit, capped bool) string {
	shown, size := 0, 0
	files := map[string]bool{}
	var lines []string
	for _, h := range hits {
		line := h.String()
		if shown >= grepMaxLines || (shown > 0 && size+len(line)+1 > grepMaxBytes) {
			break
		}
		lines = append(lines, line)
		files[h.rel] = true
		shown++
		size += len(line) + 1
	}
	omitted := len(hits) - shown
	if omitted == 0 && !capped {
		return fmt.Sprintf("%d matches in %d files:\n%s", shown, len(files), strings.Join(lines, "\n"))
	}
	plus := ""
	if capped {
		plus = "+"
	}
	return fmt.Sprintf("%d matches shown (capped) in %d files:\n%s\n… [%d%s more matches omitted; narrow with a more specific pattern, an include glob, or a subdirectory path]",
		shown, len(files), strings.Join(lines, "\n"), omitted, plus)
}
