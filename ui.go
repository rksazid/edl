package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// display is where a download reports to: the terminal or the page.
type display interface {
	say(format string, args ...any)
	file(dest string, size int64) // what is being saved, and its size or -1
	progress(size, left int64, speed float64, open int, todo [][2]int64)
}

// screen prints messages and one progress line that updates in place.
type screen struct {
	out   io.Writer
	fancy bool // a terminal, not a log file

	mu     sync.Mutex
	drawn  bool
	asking bool
	last   time.Time
}

func (s *screen) say(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clear()
	fmt.Fprintf(s.out, format+"\n", args...)
}

func (s *screen) clear() {
	if s.drawn {
		fmt.Fprint(s.out, "\r\033[K")
		s.drawn = false
	}
}

// ask shows a question and holds back the progress line until done is called.
func (s *screen) ask(question string) (done func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clear()
	fmt.Fprint(s.out, question)
	s.asking = true
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.asking = false
	}
}

func (s *screen) file(dest string, size int64) {
	text := "size unknown"
	if size > 0 {
		text = bytesText(size)
	}
	s.say("%s   %s", filepath.Base(dest), text)
}

func (s *screen) progress(size, left int64, speed float64, open int, _ [][2]int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.asking {
		return
	}
	if size < 0 { // not known, and left counts down from zero
		s.line("", fmt.Sprintf("%s  %s/s", bytesText(-left), bytesText(int64(speed))))
		return
	}
	share := float64(size-left) / float64(size)
	eta := "--"
	if speed > 1024 {
		eta = short(time.Duration(float64(left) / speed * float64(time.Second)))
	}
	text := fmt.Sprintf("%3.0f%%  %s of %s  %s/s  %s left  %d conn",
		share*100, bytesText(size-left), bytesText(size), bytesText(int64(speed)), eta, open)
	const width = 20
	full := int(share * width)
	s.line(strings.Repeat("█", full)+strings.Repeat("░", width-full)+" ", text)
}

// line replaces the progress line, or prints one now and then to a log file.
func (s *screen) line(bar, text string) {
	if !s.fancy {
		if time.Since(s.last) >= 3*time.Second {
			s.last = time.Now()
			fmt.Fprintln(s.out, text)
		}
		return
	}
	s.clear()
	fmt.Fprint(s.out, bar+text)
	s.drawn = true
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0 && os.Getenv("TERM") != "dumb"
}

func bytesText(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d KB", n>>10)
}

func short(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	case d >= time.Minute:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%ds", int(d.Seconds()))
}

// withoutLink drops the link from a network error. A signed link gives access
// to the file, so it must not end up in logs.
func withoutLink(err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		return u.Err
	}
	return err
}
