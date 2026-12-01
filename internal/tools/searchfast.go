package tools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const binarySniffBytes = 8192

var (
	headPool    = sync.Pool{New: func() any { b := make([]byte, binarySniffBytes); return &b }}
	scanBufPool = sync.Pool{New: func() any { b := make([]byte, 64*1024); return &b }}
)

// ---- ripgrep -------------------------------------------------------------

var (
	rgOnce     sync.Once
	rgResolved string
	// rgOverride and rgDisabled exist so tests can force or forbid the rg path.
	rgOverride string
	rgDisabled bool
	// rgRuns counts rg invocations (observed by tests).
	rgRuns atomic.Int64
)

// findRg returns the path of the rg binary, or "" when the Go fallback should
// be used. WOMBAT_NO_RG=1 forces the fallback.
func findRg() string {
	if rgDisabled || os.Getenv("WOMBAT_NO_RG") != "" {
		return ""
	}
	if rgOverride != "" {
		return rgOverride
	}
	rgOnce.Do(func() { rgResolved, _ = exec.LookPath("rg") })
	return rgResolved
}

func rgBaseArgs() []string {
	args := []string{"--no-config", "--color", "never", "--hidden", "--no-require-git", "--no-messages"}
	names := make([]string, 0, len(skipDirs))
	for name := range skipDirs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		args = append(args, "-g", "!"+name)
	}
	return args
}

// rgGrep runs ripgrep over root. ok=false means the caller must use the Go
// path (rg missing, or it failed). The include glob is applied here, not via
// rg -g, because an rg whitelist glob would override .gitignore.
func rgGrep(ctx context.Context, root, pattern string, includeRe *regexp.Regexp, include string) (hits []grepHit, capped, ok bool) {
	bin := findRg()
	if bin == "" {
		return nil, false, false
	}
	// --sort path keeps results in a stable order, so a capped search returns
	// the same first matches every time, like the built-in walk.
	args := append(rgBaseArgs(), "--sort", "path", "--null", "--no-heading", "--line-number", "--with-filename",
		"--max-filesize", strconv.Itoa(grepMaxFile), "--max-columns", "1000", "--max-columns-preview",
		"-e", pattern, "--", ".")
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.Dir = root
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, false
	}
	rgRuns.Add(1)
	if err := cmd.Start(); err != nil {
		return nil, false, false
	}
	r := bufio.NewReaderSize(stdout, 256*1024)
	skipped := map[string]bool{} // rel path -> skipped (protected or not included by the include glob)
	for {
		line, err := r.ReadString('\n')
		if len(line) > 0 {
			line = strings.TrimSuffix(line, "\n")
			if h, good := parseRgLine(line); good {
				skip, seen := skipped[h.rel]
				if !seen && (includeRe == nil || matchPath(includeRe, include, h.rel)) {
					skip = isProtectedPath(filepath.Join(root, filepath.FromSlash(h.rel)))
				} else if !seen {
					skip = true // excluded by include; remember so it is checked once
				}
				if !seen {
					skipped[h.rel] = skip
				}
				if !skip {
					hits = append(hits, h)
					if len(hits) > grepScanLimit {
						capped = true
						cancel() // plenty collected; stop rg early
						break
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	_, _ = io.Copy(io.Discard, stdout)
	werr := cmd.Wait()
	if !capped && werr != nil {
		var ee *exec.ExitError
		if errors.As(werr, &ee) && ee.ExitCode() == 1 {
			return nil, false, true // no matches
		}
		return nil, false, false // exit 2 or anything else: fall back
	}
	// rg output order is nondeterministic; match Go walk order (dirs before
	// same-prefix files) so both paths agree.
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].rel != hits[j].rel {
			return strings.ReplaceAll(hits[i].rel, "/", "\x00") < strings.ReplaceAll(hits[j].rel, "/", "\x00")
		}
		return hits[i].line < hits[j].line
	})
	if len(hits) > grepScanLimit {
		hits, capped = hits[:grepScanLimit], true
	}
	return hits, capped, true
}

// parseRgLine parses "path\0line:text" from rg --null output.
func parseRgLine(line string) (grepHit, bool) {
	i := strings.IndexByte(line, 0)
	if i < 0 {
		return grepHit{}, false
	}
	rest := line[i+1:]
	j := strings.IndexByte(rest, ':')
	if j < 0 {
		return grepHit{}, false
	}
	n, err := strconv.Atoi(rest[:j])
	if err != nil {
		return grepHit{}, false
	}
	rel := strings.TrimPrefix(filepath.ToSlash(line[:i]), "./")
	return grepHit{rel: rel, line: n, text: hitText(rest[j+1:])}, true
}

// rgGlob lists files with rg --files (which honours .gitignore) and applies
// the tool's own glob semantics to the listing.
func rgGlob(ctx context.Context, root, pattern string, re *regexp.Regexp) ([]string, bool) {
	bin := findRg()
	if bin == "" {
		return nil, false
	}
	args := append(rgBaseArgs(), "--files", "--", ".")
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = root
	rgRuns.Add(1)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return nil, true // no files at all
		}
		return nil, false
	}
	var matches []string
	for _, line := range bytes.Split(out, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		rel := strings.TrimPrefix(filepath.ToSlash(string(line)), "./")
		if matchPath(re, pattern, rel) {
			matches = append(matches, rel)
		}
	}
	return matches, true
}

// ---- Go fallback ---------------------------------------------------------

type grepCandidate struct{ path, rel string }

// goGrep walks root, honouring the root .gitignore, and scans candidate files
// on several goroutines. Results keep walk order.
func goGrep(root string, re, includeRe *regexp.Regexp, include string) ([]grepHit, bool) {
	var files []grepCandidate
	_ = walk(root, loadSimpleIgnore(root), func(path string, d fs.DirEntry) error {
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		if includeRe != nil && !matchPath(includeRe, include, rel) {
			return nil
		}
		if isProtectedPath(path) {
			return nil
		}
		if info, err := d.Info(); err != nil || info.Size() > grepMaxFile {
			return nil
		}
		files = append(files, grepCandidate{path, filepath.ToSlash(rel)})
		return nil
	})

	results := make([][]grepHit, len(files))
	var next, total atomic.Int64
	workers := min(runtime.GOMAXPROCS(0), 8, max(len(files), 1))
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= len(files) || total.Load() >= grepScanLimit {
					return
				}
				hits := scanFile(files[i], re)
				results[i] = hits
				total.Add(int64(len(hits)))
			}
		}()
	}
	wg.Wait()

	var out []grepHit
	for _, hits := range results {
		for _, h := range hits {
			if len(out) >= grepScanLimit {
				return out, true
			}
			out = append(out, h)
		}
	}
	return out, false
}

// scanFile streams a file line by line, giving up on binary files after
// sniffing only the first few KB.
func scanFile(c grepCandidate, re *regexp.Regexp) []grepHit {
	f, err := os.Open(c.path)
	if err != nil {
		return nil
	}
	defer f.Close()
	headp := headPool.Get().(*[]byte)
	defer headPool.Put(headp)
	n, _ := io.ReadFull(f, *headp)
	head := (*headp)[:n]
	if bytes.IndexByte(head, 0) >= 0 {
		return nil
	}
	sc := bufio.NewScanner(io.MultiReader(bytes.NewReader(head), f))
	bufp := scanBufPool.Get().(*[]byte)
	defer scanBufPool.Put(bufp)
	sc.Buffer(*bufp, 1024*1024)
	var hits []grepHit
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimRight(sc.Text(), "\r")
		if !re.MatchString(line) {
			continue
		}
		hits = append(hits, grepHit{rel: c.rel, line: lineNo, text: hitText(line)})
		if len(hits) >= grepScanLimit {
			break
		}
	}
	return hits
}

// ---- minimal .gitignore --------------------------------------------------

type ignoreRule struct {
	name     string         // literal name, when re is nil
	re       *regexp.Regexp // glob over the base name
	dirOnly  bool
	anchored bool // pattern had a leading slash: only top-level entries
	negate   bool // "!pattern": un-ignores what an earlier rule ignored
}

// simpleIgnore understands the common subset of .gitignore: directory names,
// file names, *.ext style globs, /anchored single names and "!" negations of
// those, with git's rule that the last matching line wins. Patterns with inner
// slashes are skipped, and a negation it cannot read disables the whole file,
// so it never hides a file git would show.
type simpleIgnore struct{ rules []ignoreRule }

func loadSimpleIgnore(root string) *simpleIgnore {
	data, err := os.ReadFile(filepath.Join(root, ".gitignore"))
	if err != nil {
		return nil
	}
	return parseSimpleIgnore(string(data))
}

func parseSimpleIgnore(text string) *simpleIgnore {
	ig := &simpleIgnore{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, " \t\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		rule := ignoreRule{}
		if strings.HasPrefix(line, "!") {
			rule.negate = true
			line = line[1:]
		}
		if strings.HasSuffix(line, "/") {
			rule.dirOnly = true
			line = strings.TrimRight(line, "/")
		}
		if strings.HasPrefix(line, "/") {
			rule.anchored = true
			line = line[1:]
		}
		if line == "" || strings.Contains(line, "/") || strings.Contains(line, "[") || strings.Contains(line, "\\") {
			if rule.negate {
				return nil
			}
			continue
		}
		if strings.ContainsAny(line, "*?") {
			re, err := globToRegexp(line)
			if err != nil {
				if rule.negate {
					return nil
				}
				continue
			}
			rule.re = re
		} else {
			rule.name = line
		}
		ig.rules = append(ig.rules, rule)
	}
	if len(ig.rules) == 0 {
		return nil
	}
	return ig
}

func (ig *simpleIgnore) ignored(rel string, isDir bool) bool {
	if ig == nil {
		return false
	}
	base := rel
	topLevel := true
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		base, topLevel = rel[i+1:], false
	}
	ignored := false
	for _, r := range ig.rules {
		if r.dirOnly && !isDir {
			continue
		}
		if r.anchored && !topLevel {
			continue
		}
		if r.re != nil && r.re.MatchString(base) || r.re == nil && r.name == base {
			ignored = !r.negate
		}
	}
	return ignored
}
