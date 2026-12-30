//go:build !windows

package openfolder

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/mattn/go-isatty"
)

// IsInteractiveTTY reports whether f is attached to a real terminal.
func IsInteractiveTTY(f *os.File) bool {
	if f == nil {
		return false
	}
	return isatty.IsTerminal(f.Fd())
}

func defaultPromptChoice(in *os.File, out io.Writer, title string, items []string) (int, error) {
	if len(items) == 0 {
		return -1, ErrCancelled
	}
	if title != "" {
		fmt.Fprintln(out, title)
	}
	for i, item := range items {
		fmt.Fprintf(out, "  %d. %s\n", i+1, item)
	}
	fmt.Fprintf(out, `Choose [1-%d] (Enter for 1, q to cancel; ctrl+\ leaves an attached terminal): `, len(items))
	br := bufio.NewReader(in)
	line, err := br.ReadString('\n')
	if err != nil && len(line) == 0 {
		return -1, ErrCancelled
	}
	s := strings.TrimSpace(line)
	if s == "" {
		return 0, nil
	}
	if strings.EqualFold(s, "q") || strings.EqualFold(s, "quit") || strings.EqualFold(s, "cancel") || s == "\x1b" {
		return -1, ErrCancelled
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > len(items) {
		return -1, fmt.Errorf("invalid choice %q (expected 1-%d)", s, len(items))
	}
	return n - 1, nil
}

func defaultPromptLine(in io.Reader, out io.Writer, prompt, defaultVal string) (string, error) {
	if defaultVal != "" {
		fmt.Fprintf(out, "%s [%s]: ", prompt, defaultVal)
	} else {
		fmt.Fprintf(out, "%s: ", prompt)
	}
	br := bufio.NewReader(in)
	line, err := br.ReadString('\n')
	if err != nil && len(line) == 0 {
		return "", ErrCancelled
	}
	s := strings.TrimSpace(line)
	if s == "\x1b" {
		return "", ErrCancelled
	}
	if s == "" {
		return defaultVal, nil
	}
	return s, nil
}

func defaultPromptConfirm(in io.Reader, out io.Writer, prompt string, defaultYes bool) (bool, error) {
	hint := "[y/N]"
	if defaultYes {
		hint = "[Y/n]"
	}
	fmt.Fprintf(out, "%s %s: ", prompt, hint)
	br := bufio.NewReader(in)
	line, err := br.ReadString('\n')
	if err != nil && len(line) == 0 {
		return false, ErrCancelled
	}
	s := strings.ToLower(strings.TrimSpace(line))
	if s == "" {
		return defaultYes, nil
	}
	if s == "\x1b" {
		return false, ErrCancelled
	}
	return s == "y" || s == "yes", nil
}

func waitEnterOrCancel(ctx context.Context, in *os.File) error {
	ch := make(chan error, 1)
	go func() {
		if in == nil {
			ch <- ErrCancelled
			return
		}
		br := bufio.NewReader(in)
		line, err := br.ReadString('\n')
		if err != nil && len(line) == 0 {
			ch <- ErrCancelled
			return
		}
		s := strings.TrimSpace(line)
		if strings.EqualFold(s, "q") || strings.EqualFold(s, "quit") || s == "\x1b" {
			ch <- ErrCancelled
			return
		}
		ch <- nil
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-ch:
		return err
	}
}
