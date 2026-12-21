package events

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const maxLogBytes = 10 * 1024 * 1024 // 10 MiB before rotation to events.log.1

// Logger writes single-line, greppable structured events to events.log.
type Logger struct {
	mu   sync.Mutex
	path string
	file *os.File
	size int64
}

// Open creates or appends to events.log inside dir. If dir is empty, logging is a no-op (useful in unit tests).
func Open(dir string) (*Logger, error) {
	if dir == "" {
		return &Logger{}, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	p := filepath.Join(dir, "events.log")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	var sz int64
	if info, err := f.Stat(); err == nil {
		sz = info.Size()
	}
	return &Logger{path: p, file: f, size: sz}, nil
}

// Log writes one greppable line: "2026-12-21T11:30:00Z INFO event key=val ...".
func (l *Logger) Log(level, event string, kv ...any) {
	if l == nil || l.file == nil {
		return
	}
	var b strings.Builder
	b.WriteString(time.Now().UTC().Format(time.RFC3339))
	b.WriteByte(' ')
	b.WriteString(level)
	b.WriteByte(' ')
	b.WriteString(event)
	for i := 0; i+1 < len(kv); i += 2 {
		b.WriteByte(' ')
		fmt.Fprintf(&b, "%v=%s", kv[i], sanitize(fmt.Sprint(kv[i+1])))
	}
	b.WriteByte('\n')
	line := b.String()

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.size+int64(len(line)) > maxLogBytes {
		l.rotateLocked()
	}
	if n, err := l.file.WriteString(line); err == nil {
		l.size += int64(n)
	}
}

func (l *Logger) Info(event string, kv ...any) { l.Log("INFO", event, kv...) }
func (l *Logger) Warn(event string, kv ...any) { l.Log("WARN", event, kv...) }
func (l *Logger) Error(event string, kv ...any) { l.Log("ERROR", event, kv...) }

func (l *Logger) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	err := l.file.Close()
	l.file = nil
	return err
}

func (l *Logger) rotateLocked() {
	_ = l.file.Close()
	_ = os.Remove(l.path + ".1")
	_ = os.Rename(l.path, l.path+".1")
	if f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		l.file = f
		l.size = 0
	}
}

func sanitize(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	if strings.ContainsAny(s, " \t=\"") {
		return fmt.Sprintf("%q", s)
	}
	return s
}
