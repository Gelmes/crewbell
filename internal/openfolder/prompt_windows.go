//go:build windows

package openfolder

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"github.com/mattn/go-isatty"
)

var (
	procGetConsoleMode    = modKernel32.NewProc("GetConsoleMode")
	procSetConsoleMode    = modKernel32.NewProc("SetConsoleMode")
	procReadConsoleInputW = modKernel32.NewProc("ReadConsoleInputW")
)

const (
	enableProcessedInput            = 0x0001
	enableLineInput                 = 0x0002
	enableEchoInput                 = 0x0004
	enableVirtualTerminalProcessing = 0x0004

	keyEventType = 0x0001
	vkBack       = 0x08
	vkReturn     = 0x0D
	vkEscape     = 0x1B
	vkUp         = 0x26
	vkDown       = 0x28

	rightCtrlPressed = 0x0004
	leftCtrlPressed  = 0x0008
)

type keyEventRecord struct {
	bKeyDown          int32
	wRepeatCount      uint16
	wVirtualKeyCode   uint16
	wVirtualScanCode  uint16
	unicodeChar       uint16
	dwControlKeyState uint32
}

type inputRecord struct {
	eventType uint16
	_         uint16
	keyEvent  keyEventRecord
}

// IsInteractiveTTY reports whether f is attached to a real terminal (Windows Console or Git Bash/mintty).
func IsInteractiveTTY(f *os.File) bool {
	if f == nil {
		return false
	}
	fd := f.Fd()
	return isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd)
}

// defaultPromptChoice displays an interactive choice menu.
// On a native Windows Console (PowerShell 5.1, cmd, Windows Terminal), it supports
// arrow keys (Up/Down), digit shortcuts (1..9), Enter (select highlighted / first), and Esc/Ctrl+C (cancel).
// On Git Bash (mintty/Cygwin PTY), it falls back cleanly to a numbered line prompt.
func defaultPromptChoice(in *os.File, out io.Writer, title string, items []string) (int, error) {
	if len(items) == 0 {
		return -1, ErrCancelled
	}
	if in != nil && isatty.IsTerminal(in.Fd()) {
		if idx, err := promptChoiceWinConsole(in, out, title, items); err == nil || errors.Is(err, ErrCancelled) {
			return idx, err
		}
	}
	return promptChoiceLine(in, out, title, items)
}

func promptChoiceWinConsole(in *os.File, out io.Writer, title string, items []string) (int, error) {
	hIn := syscall.Handle(in.Fd())
	var oldMode uint32
	r, _, err := procGetConsoleMode.Call(uintptr(hIn), uintptr(unsafe.Pointer(&oldMode)))
	if r == 0 {
		return -1, err
	}
	rawMode := oldMode &^ (enableLineInput | enableEchoInput | enableProcessedInput)
	r, _, err = procSetConsoleMode.Call(uintptr(hIn), uintptr(rawMode))
	if r == 0 {
		return -1, err
	}
	defer procSetConsoleMode.Call(uintptr(hIn), uintptr(oldMode))

	vtEnabled := false
	if outFile, ok := out.(*os.File); ok && isatty.IsTerminal(outFile.Fd()) {
		hOut := syscall.Handle(outFile.Fd())
		var outMode uint32
		if r2, _, _ := procGetConsoleMode.Call(uintptr(hOut), uintptr(unsafe.Pointer(&outMode))); r2 != 0 {
			if outMode&enableVirtualTerminalProcessing != 0 {
				vtEnabled = true
			} else if r3, _, _ := procSetConsoleMode.Call(uintptr(hOut), uintptr(outMode|enableVirtualTerminalProcessing)); r3 != 0 {
				vtEnabled = true
				defer procSetConsoleMode.Call(uintptr(hOut), uintptr(outMode))
			}
		}
	}

	selected := 0
	if title != "" {
		fmt.Fprintln(out, title)
	}
	render := func(redraw bool) {
		if redraw && vtEnabled {
			fmt.Fprintf(out, "\x1b[%dA", len(items)+1)
		}
		for i, item := range items {
			prefix := "  "
			if i == selected {
				prefix = "> "
			}
			if vtEnabled {
				fmt.Fprintf(out, "\x1b[2K\r%s%d. %s\n", prefix, i+1, item)
			} else {
				fmt.Fprintf(out, "%s%d. %s\n", prefix, i+1, item)
			}
		}
		hint := `Use arrows or number, Enter to select, Esc/Ctrl+C to cancel (ctrl+\ leaves an attached terminal)`
		if vtEnabled {
			fmt.Fprintf(out, "\x1b[2K\r%s\n", hint)
		} else {
			fmt.Fprintf(out, "%s\n", hint)
		}
	}

	render(false)
	var rec inputRecord
	var read uint32
	for {
		r, _, err := procReadConsoleInputW.Call(
			uintptr(hIn),
			uintptr(unsafe.Pointer(&rec)),
			1,
			uintptr(unsafe.Pointer(&read)),
		)
		if r == 0 {
			return -1, err
		}
		if read == 0 || rec.eventType != keyEventType || rec.keyEvent.bKeyDown == 0 {
			continue
		}
		ke := rec.keyEvent
		ctrlDown := (ke.dwControlKeyState & (leftCtrlPressed | rightCtrlPressed)) != 0
		if ke.unicodeChar == 3 || (ctrlDown && (ke.wVirtualKeyCode == 'C' || ke.wVirtualKeyCode == 'c')) || ke.wVirtualKeyCode == vkEscape {
			return -1, ErrCancelled
		}
		switch ke.wVirtualKeyCode {
		case vkReturn:
			return selected, nil
		case vkUp:
			if selected > 0 {
				selected--
			} else {
				selected = len(items) - 1
			}
			render(true)
			continue
		case vkDown:
			selected = (selected + 1) % len(items)
			render(true)
			continue
		}
		if ke.unicodeChar >= '1' && ke.unicodeChar <= '9' {
			idx := int(ke.unicodeChar - '1')
			if idx >= 0 && idx < len(items) {
				return idx, nil
			}
		}
	}
}

func promptChoiceLine(in io.Reader, out io.Writer, title string, items []string) (int, error) {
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

// defaultPromptLine reads a line of text. On a native Windows Console it uses
// ReadConsoleInputW in raw mode so Esc and Ctrl+C cancel cleanly without
// triggering cmd.exe's "Terminate batch job (Y/N)?" prompt.
func defaultPromptLine(in *os.File, out io.Writer, prompt, defaultVal string) (string, error) {
	if in != nil && isatty.IsTerminal(in.Fd()) {
		if val, err := promptLineWinConsole(in, out, prompt, defaultVal); err == nil || errors.Is(err, ErrCancelled) {
			return val, err
		}
	}
	return promptLineBuffered(in, out, prompt, defaultVal)
}

func promptLineWinConsole(in *os.File, out io.Writer, prompt, defaultVal string) (string, error) {
	hIn := syscall.Handle(in.Fd())
	var oldMode uint32
	r, _, err := procGetConsoleMode.Call(uintptr(hIn), uintptr(unsafe.Pointer(&oldMode)))
	if r == 0 {
		return "", err
	}
	rawMode := oldMode &^ (enableLineInput | enableEchoInput | enableProcessedInput)
	r, _, err = procSetConsoleMode.Call(uintptr(hIn), uintptr(rawMode))
	if r == 0 {
		return "", err
	}
	defer procSetConsoleMode.Call(uintptr(hIn), uintptr(oldMode))

	if defaultVal != "" {
		fmt.Fprintf(out, "%s [%s] (Esc/Ctrl+C to cancel): ", prompt, defaultVal)
	} else {
		fmt.Fprintf(out, "%s (Esc/Ctrl+C to cancel): ", prompt)
	}

	var buf []rune
	var rec inputRecord
	var read uint32
	for {
		r, _, err := procReadConsoleInputW.Call(
			uintptr(hIn),
			uintptr(unsafe.Pointer(&rec)),
			1,
			uintptr(unsafe.Pointer(&read)),
		)
		if r == 0 {
			return "", err
		}
		if read == 0 || rec.eventType != keyEventType || rec.keyEvent.bKeyDown == 0 {
			continue
		}
		ke := rec.keyEvent
		ctrlDown := (ke.dwControlKeyState & (leftCtrlPressed | rightCtrlPressed)) != 0
		if ke.unicodeChar == 3 || (ctrlDown && (ke.wVirtualKeyCode == 'C' || ke.wVirtualKeyCode == 'c')) || ke.wVirtualKeyCode == vkEscape {
			fmt.Fprintln(out)
			return "", ErrCancelled
		}
		if ke.wVirtualKeyCode == vkReturn {
			fmt.Fprintln(out)
			s := strings.TrimSpace(string(buf))
			if s == "" {
				return defaultVal, nil
			}
			return s, nil
		}
		if ke.wVirtualKeyCode == vkBack || ke.unicodeChar == '\b' {
			if len(buf) > 0 {
				buf = buf[:len(buf)-1]
				fmt.Fprint(out, "\b \b")
			}
			continue
		}
		if ke.unicodeChar >= 32 {
			ch := rune(ke.unicodeChar)
			buf = append(buf, ch)
			fmt.Fprintf(out, "%c", ch)
		}
	}
}

func promptLineBuffered(in io.Reader, out io.Writer, prompt, defaultVal string) (string, error) {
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

// defaultPromptConfirm asks a yes/no question. On a native Windows Console it uses
// ReadConsoleInputW in raw mode so Esc and Ctrl+C cancel cleanly without
// triggering cmd.exe's "Terminate batch job (Y/N)?" prompt.
func defaultPromptConfirm(in *os.File, out io.Writer, prompt string, defaultYes bool) (bool, error) {
	if in != nil && isatty.IsTerminal(in.Fd()) {
		if ok, err := promptConfirmWinConsole(in, out, prompt, defaultYes); err == nil || errors.Is(err, ErrCancelled) {
			return ok, err
		}
	}
	return promptConfirmBuffered(in, out, prompt, defaultYes)
}

func promptConfirmWinConsole(in *os.File, out io.Writer, prompt string, defaultYes bool) (bool, error) {
	hIn := syscall.Handle(in.Fd())
	var oldMode uint32
	r, _, err := procGetConsoleMode.Call(uintptr(hIn), uintptr(unsafe.Pointer(&oldMode)))
	if r == 0 {
		return false, err
	}
	rawMode := oldMode &^ (enableLineInput | enableEchoInput | enableProcessedInput)
	r, _, err = procSetConsoleMode.Call(uintptr(hIn), uintptr(rawMode))
	if r == 0 {
		return false, err
	}
	defer procSetConsoleMode.Call(uintptr(hIn), uintptr(oldMode))

	hint := "[y/N]"
	if defaultYes {
		hint = "[Y/n]"
	}
	fmt.Fprintf(out, "%s %s: ", prompt, hint)

	var rec inputRecord
	var read uint32
	for {
		r, _, err := procReadConsoleInputW.Call(
			uintptr(hIn),
			uintptr(unsafe.Pointer(&rec)),
			1,
			uintptr(unsafe.Pointer(&read)),
		)
		if r == 0 {
			return false, err
		}
		if read == 0 || rec.eventType != keyEventType || rec.keyEvent.bKeyDown == 0 {
			continue
		}
		ke := rec.keyEvent
		ctrlDown := (ke.dwControlKeyState & (leftCtrlPressed | rightCtrlPressed)) != 0
		if ke.unicodeChar == 3 || (ctrlDown && (ke.wVirtualKeyCode == 'C' || ke.wVirtualKeyCode == 'c')) || ke.wVirtualKeyCode == vkEscape {
			fmt.Fprintln(out)
			return false, ErrCancelled
		}
		if ke.wVirtualKeyCode == vkReturn {
			fmt.Fprintln(out)
			return defaultYes, nil
		}
		switch ke.unicodeChar {
		case 'y', 'Y':
			fmt.Fprintln(out, "y")
			return true, nil
		case 'n', 'N':
			fmt.Fprintln(out, "n")
			return false, nil
		}
	}
}

func promptConfirmBuffered(in io.Reader, out io.Writer, prompt string, defaultYes bool) (bool, error) {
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

// waitEnterOrCancel waits for the user to press Enter (returns nil), or cancel via
// Esc/Ctrl+C/q/EOF (returns ErrCancelled), or for ctx to be cancelled (returns ctx.Err()).
// On a native Windows Console it uses WaitForSingleObject with a short poll so cancelling ctx
// (e.g. when the agent starts elsewhere and auto-reattaches) exits promptly without leaking a
// blocking Read on stdin.
func waitEnterOrCancel(ctx context.Context, in *os.File) error {
	if in != nil && isatty.IsTerminal(in.Fd()) {
		return waitEnterOrCancelWinConsole(ctx, in)
	}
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

func waitEnterOrCancelWinConsole(ctx context.Context, in *os.File) error {
	hIn := syscall.Handle(in.Fd())
	var oldMode uint32
	r, _, err := procGetConsoleMode.Call(uintptr(hIn), uintptr(unsafe.Pointer(&oldMode)))
	if r == 0 {
		return err
	}
	rawMode := oldMode &^ (enableLineInput | enableEchoInput | enableProcessedInput)
	r, _, err = procSetConsoleMode.Call(uintptr(hIn), uintptr(rawMode))
	if r == 0 {
		return err
	}
	defer procSetConsoleMode.Call(uintptr(hIn), uintptr(oldMode))

	var rec inputRecord
	var read uint32
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ev, werr := syscall.WaitForSingleObject(hIn, 150)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if werr != nil {
			return werr
		}
		if ev == syscall.WAIT_TIMEOUT {
			continue
		}
		if ev != syscall.WAIT_OBJECT_0 {
			return ErrCancelled
		}
		r, _, err := procReadConsoleInputW.Call(
			uintptr(hIn),
			uintptr(unsafe.Pointer(&rec)),
			1,
			uintptr(unsafe.Pointer(&read)),
		)
		if r == 0 {
			return err
		}
		if read == 0 || rec.eventType != keyEventType || rec.keyEvent.bKeyDown == 0 {
			continue
		}
		ke := rec.keyEvent
		ctrlDown := (ke.dwControlKeyState & (leftCtrlPressed | rightCtrlPressed)) != 0
		if ke.unicodeChar == 3 || (ctrlDown && (ke.wVirtualKeyCode == 'C' || ke.wVirtualKeyCode == 'c')) || ke.wVirtualKeyCode == vkEscape || ke.unicodeChar == 'q' || ke.unicodeChar == 'Q' {
			return ErrCancelled
		}
		if ke.wVirtualKeyCode == vkReturn {
			return nil
		}
	}
}
