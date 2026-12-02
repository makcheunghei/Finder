package logger

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestSinkFilteringAndJSON(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	first := filepath.Join(t.TempDir(), "app.log")
	second := filepath.Join(t.TempDir(), "api.log")
	if err := AddOutput(Config{Output: first, Levels: "warning", ApiLevels: "error", ApiPathExclude: "^/health", Utc: true, Json: true}); err != nil {
		t.Fatal(err)
	}
	if err := AddOutput(Config{Output: second, Levels: "debug", ApiLevels: "debug,info", NoColors: true}); err != nil {
		t.Fatal(err)
	}
	Info("omit this")
	Warningf("file %s", "changed")
	Debug("detail")
	ApiPath(200, "/files", "listed")
	ApiPath(502, "/health", "private health diagnostic")
	Api(503, "backend busy")
	Reset()
	raw, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	var records []struct {
		Level, Message, Time string
		Status               int
	}
	file, err := os.Open(first)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		var record struct {
			Level, Message, Time string
			Status               int
		}
		if err := json.Unmarshal(lines.Bytes(), &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	if err := lines.Err(); err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 || records[0].Message != "file changed" || records[0].Level != "warning" || records[1].Status != 503 || records[1].Time[len(records[1].Time)-1] != 'Z' {
		t.Fatalf("unexpected filtered JSON: %s", raw)
	}
	text, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"detail", "listed"}
	for _, s := range want {
		if !strings.Contains(string(text), s) {
			t.Fatalf("missing %q: %s", s, text)
		}
	}
	for _, s := range []string{"omit this", "file changed", "backend busy", "private health diagnostic", "\x1b"} {
		if strings.Contains(string(text), s) {
			t.Fatalf("unexpected %q: %s", s, text)
		}
	}
}

func TestConcurrentWritesAndInvalidConfig(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	path := filepath.Join(t.TempDir(), "events")
	if err := AddOutput(Config{Output: path, ApiPathExclude: "["}); err == nil {
		t.Fatal("invalid filter accepted")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("failed configuration created its output")
	}
	if err := AddOutput(Config{Output: path, Json: true}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range 50 {
				Infof("%d/%d", worker, n)
			}
		}()
	}
	wg.Wait()
	Reset()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var line struct{ Message string }
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			t.Fatal(err)
		}
		seen[line.Message] = true
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	for n := range 8 {
		for i := range 50 {
			if !seen[fmt.Sprintf("%d/%d", n, i)] {
				t.Fatal("missing concurrent record")
			}
		}
	}
}
