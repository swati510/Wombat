package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// makeBenchTree writes n small source files spread over 100 directories.
// Every 50th file contains the marker NEEDLE_MARK.
func makeBenchTree(tb testing.TB, n int) string {
	tb.Helper()
	dir := tb.TempDir()
	var sb strings.Builder
	for i := 0; i < n; i++ {
		sb.Reset()
		sb.WriteString("package p\n\n")
		for l := 0; l < 80; l++ {
			fmt.Fprintf(&sb, "func f%d_%d(x int) int { return x*%d + %d }\n", i, l, l, i)
		}
		if i%50 == 0 {
			sb.WriteString("// NEEDLE_MARK here\n")
		}
		d := filepath.Join(dir, fmt.Sprintf("pkg%03d", i%100))
		if err := os.MkdirAll(d, 0o755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, fmt.Sprintf("f%d.go", i)), []byte(sb.String()), 0o644); err != nil {
			tb.Fatal(err)
		}
	}
	return dir
}

func benchTool(b *testing.B, tool Tool, dir, args string) {
	env := &Env{Dir: dir}
	raw := json.RawMessage(args)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := tool.Run(context.Background(), raw, env); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGrepTree5k(b *testing.B) {
	benchTool(b, &Grep{}, makeBenchTree(b, 5000), `{"pattern":"NEEDLE_MARK"}`)
}

func BenchmarkGlobTree5k(b *testing.B) {
	benchTool(b, &Glob{}, makeBenchTree(b, 5000), `{"pattern":"**/f12*.go"}`)
}

func BenchmarkGrepRepo(b *testing.B) {
	root, err := filepath.Abs("../..")
	if err != nil {
		b.Fatal(err)
	}
	benchTool(b, &Grep{}, root, `{"pattern":"func Test\\w+","include":"*.go"}`)
}
