package app

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// Run with -run '^$' -bench '^BenchmarkSearchHTTP$' -benchtime=5x -count=1
// to match the Phase 0 loopback protocol.
func BenchmarkSearchHTTP(b *testing.B) {
	for _, count := range []int{1_000, 10_000, 100_000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			root := b.TempDir()
			files := filepath.Join(root, "files")
			folder := filepath.Join(files, "cohort")
			if err := os.MkdirAll(folder, 0700); err != nil {
				b.Fatal(err)
			}
			expected := make([]string, 0, count/100)
			for i := range count {
				prefix := "document"
				if i%100 == 0 {
					prefix = "needlematch"
				}
				name := fmt.Sprintf("%s-%06d.txt", prefix, i)
				if err := os.WriteFile(filepath.Join(folder, name), []byte("sample"), 0600); err != nil {
					b.Fatal(err)
				}
				if i%100 == 0 {
					expected = append(expected, "FastData:"+name)
				}
			}
			cfg := Config{Database: filepath.Join(root, "finder.sqlite"), Sources: []SourceConfig{
				{Name: "FastData", Files: files, ReadOnly: true},
			}}
			f := openSearchFixture(b, cfg)
			token, _ := f.login(b, "admin", "native")
			request := url.Values{"terms": {"needlematch"}, "scope": {"FastData:/cohort"}, "limit": {"1000"}}
			assertSearchPaths(b, f.search(b, b.Context(), request, token, nil, 200), expected...)
			var elapsed []float64
			for b.Loop() {
				start := time.Now()
				hits := f.search(b, b.Context(), request, token, nil, 200)
				elapsed = append(elapsed, float64(time.Since(start))/float64(time.Millisecond))
				assertSearchPaths(b, hits, expected...)
			}
			slices.Sort(elapsed)
			b.ReportMetric(0, "ns/op")
			b.ReportMetric(elapsed[int(math.Ceil(0.95*float64(len(elapsed))))-1], "p95_ms")
		})
	}
}
