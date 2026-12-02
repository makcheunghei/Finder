// Package logger provides Finder's application and HTTP request log sinks.
package logger

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

type Config struct {
	Levels, ApiLevels, Output, ApiPathExclude string
	Utc, Json, NoColors                       bool
}

type sink struct {
	writer            io.Writer
	file              *os.File
	levels, apiLevels map[string]bool
	exclude           *regexp.Regexp
	utc, json, colors bool
}

var (
	mu    sync.Mutex
	sinks []sink
)

func parseLevels(input string) (map[string]bool, error) {
	if strings.TrimSpace(input) == "" {
		input = "info|warning|error|fatal"
	}
	out := make(map[string]bool)
	for _, level := range strings.FieldsFunc(strings.ToLower(input), func(c rune) bool { return c == '|' || c == ',' }) {
		switch level = strings.TrimSpace(level); level {
		case "warn":
			level = "warning"
		case "debug", "info", "warning", "error", "fatal":
		default:
			return nil, fmt.Errorf("unknown log level %q", level)
		}
		out[level] = true
	}
	return out, nil
}

// AddOutput appends a sink only after all its options have been validated.
func AddOutput(cfg Config) error {
	levels, err := parseLevels(cfg.Levels)
	if err != nil {
		return err
	}
	apiLevels, err := parseLevels(cfg.ApiLevels)
	if err != nil {
		return err
	}
	s := sink{levels: levels, apiLevels: apiLevels, utc: cfg.Utc, json: cfg.Json}
	if cfg.ApiPathExclude != "" {
		s.exclude, err = regexp.Compile(cfg.ApiPathExclude)
		if err != nil {
			return fmt.Errorf("invalid API path filter: %w", err)
		}
	}
	switch cfg.Output {
	case "", "stdout":
		s.writer = os.Stdout
	case "stderr":
		s.writer = os.Stderr
	default:
		s.file, err = os.OpenFile(cfg.Output, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		s.writer = s.file
	}
	if f, ok := s.writer.(*os.File); ok && !cfg.NoColors && s.file == nil {
		info, statErr := f.Stat()
		s.colors = statErr == nil && info.Mode()&os.ModeCharDevice != 0
	}
	mu.Lock()
	defer mu.Unlock()
	sinks = append(sinks, s)
	return nil
}

// Reset closes only the files opened by AddOutput.
func Reset() {
	mu.Lock()
	defer mu.Unlock()
	for _, s := range sinks {
		if s.file != nil {
			_ = s.file.Close()
		}
	}
	sinks = nil
}

func emit(level, path string, status int, message string) {
	mu.Lock()
	defer mu.Unlock()
	now := time.Now()
	if len(sinks) == 0 {
		if level != "debug" {
			write(os.Stderr, now, level, status, message, false, false)
		}
		return
	}
	for _, s := range sinks {
		enabled := s.levels[level]
		if status != 0 {
			enabled = s.apiLevels[level] && (s.exclude == nil || !s.exclude.MatchString(path))
		}
		if !enabled && level != "fatal" {
			continue
		}
		stamp := now
		if s.utc {
			stamp = now.UTC()
		}
		write(s.writer, stamp, level, status, message, s.json, s.colors)
	}
}

func write(w io.Writer, t time.Time, level string, status int, message string, asJSON, colors bool) {
	if asJSON {
		record := struct {
			Time    time.Time `json:"time"`
			Level   string    `json:"level"`
			Message string    `json:"message"`
			Status  int       `json:"status,omitempty"`
		}{t, level, message, status}
		_ = json.NewEncoder(w).Encode(record)
		return
	}
	label := strings.ToUpper(level)
	if status != 0 {
		label = "API " + label
	}
	if colors {
		color := "36"
		switch level {
		case "warning":
			color = "33"
		case "error", "fatal":
			color = "31"
		}
		label = "\x1b[" + color + "m" + label + "\x1b[0m"
	}
	fmt.Fprintf(w, "%s [%s] %s\n", t.Format("2006/01/02 15:04:05"), label, message)
}

func Debug(args ...any)                   { emit("debug", "", 0, fmt.Sprint(args...)) }
func Info(args ...any)                    { emit("info", "", 0, fmt.Sprint(args...)) }
func Warning(args ...any)                 { emit("warning", "", 0, fmt.Sprint(args...)) }
func Error(args ...any)                   { emit("error", "", 0, fmt.Sprint(args...)) }
func Fatal(args ...any)                   { emit("fatal", "", 0, fmt.Sprint(args...)); os.Exit(1) }
func Debugf(format string, args ...any)   { Debug(fmt.Sprintf(format, args...)) }
func Infof(format string, args ...any)    { Info(fmt.Sprintf(format, args...)) }
func Warningf(format string, args ...any) { Warning(fmt.Sprintf(format, args...)) }
func Errorf(format string, args ...any)   { Error(fmt.Sprintf(format, args...)) }
func Fatalf(format string, args ...any)   { Fatal(fmt.Sprintf(format, args...)) }
func Api(status int, message string)      { ApiPath(status, "", message) }
func ApiPath(status int, path string, message string) {
	level := "info"
	if status >= 500 {
		level = "error"
	} else if status >= 400 {
		level = "warning"
	}
	emit(level, path, status, message)
}
