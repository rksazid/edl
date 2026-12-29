package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

var errNoNewLink = errors.New("no new link")

// renewer gets a fresh link for the same file.
type renewer interface {
	renew(ctx context.Context) (string, error)
}

// herokuRenewer asks the app itself for a link, using the developer's own
// Heroku login.
type herokuRenewer struct {
	app string
	key string
	say func(string, ...any)
}

var urlLine = regexp.MustCompile(`(?m)^\s*URL:\s+(https://\S+)\s*$`)

func (h herokuRenewer) renew(ctx context.Context) (string, error) {
	if h.app == "" || !appName.MatchString(h.app) || !safeKey.MatchString(h.key) {
		return "", errors.New("could not tell which Heroku app this backup belongs to (use --app)")
	}
	if _, err := exec.LookPath("heroku"); err != nil {
		return "", errors.New("the Heroku CLI is not installed")
	}
	// Without this check a logged-out CLI waits for a key press that never comes.
	if _, err := runCommand(ctx, 30*time.Second, "heroku", "auth:whoami"); err != nil {
		return "", errors.New("the Heroku CLI is not logged in (run: heroku login)")
	}
	h.say("Link expired. Asking %s for a new one, which takes 20-40s...", h.app)
	out, err := runCommand(ctx, 3*time.Minute, "heroku", "run", "--exit-code",
		"BACKUP_FILE_PATH="+h.key, "bundle", "exec", "rake", "db_backups:download_url", "--app", h.app)
	if m := urlLine.FindStringSubmatch(strings.ReplaceAll(out, "\r", "")); m != nil {
		return m[1], nil
	}
	if err != nil {
		return "", fmt.Errorf("Heroku could not make a link for %s: %w", h.app, err)
	}
	return "", fmt.Errorf("%s did not return a link", h.app)
}

func runCommand(ctx context.Context, limit time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	// Own process group, so that a timeout or Ctrl+C also stops its children.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return out.String(), err
}

// promptRenewer asks the person to paste a new link.
type promptRenewer struct {
	lines *lineReader
	ask   func(string) (done func())
}

func (p promptRenewer) renew(ctx context.Context) (string, error) {
	done := p.ask("The link no longer works. Paste a new link to the same file, or press Enter to stop: ")
	defer done()
	line, err := p.lines.next(ctx)
	if err != nil || strings.TrimSpace(line) == "" {
		return "", errNoNewLink
	}
	return line, nil
}

// lineReader reads lines in the background, so that waiting for one can be
// interrupted.
type lineReader struct {
	src   io.Reader
	once  sync.Once
	lines chan string
}

func (r *lineReader) next(ctx context.Context) (string, error) {
	r.once.Do(func() {
		r.lines = make(chan string)
		go func() {
			defer close(r.lines)
			s := bufio.NewScanner(r.src)
			s.Buffer(nil, 64*1024)
			for s.Scan() {
				r.lines <- s.Text()
			}
		}()
	})
	select {
	case line, ok := <-r.lines:
		if !ok {
			return "", io.EOF
		}
		return line, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// linkSource holds the current link and replaces it when it stops working.
type linkSource struct {
	renewers []renewer
	say      func(string, ...any)

	mu       sync.Mutex
	link     fileLink
	gen      int  // counts replacements
	worked   bool // the server has accepted this link at least once
	rejected bool // the server has refused this link
	skew     time.Duration

	// Where the link redirects to, so that not every connection has to ask.
	target        string
	targetExpires time.Time

	renewing sync.Mutex // held while a new link is being fetched
	failures int        // counts the times that nobody gave a new link
	failed   error      // why, the last time
}

func (s *linkSource) current() (fileLink, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.link, s.gen
}

// address says where to send a request: to the end of the redirects when that
// is known (moved), or else to the link itself.
func (s *linkSource) address() (raw string, gen int, moved bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.targetWorks() {
		return s.target, s.gen, true
	}
	return s.link.raw, s.gen, false
}

func (s *linkSource) targetWorks() bool {
	return s.target != "" && !s.past(s.targetExpires)
}

// lost forgets a redirect target that stopped working.
func (s *linkSource) lost(target string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.target == target {
		s.target = ""
	}
}

// accepted notes that the link works. target is where it redirected to, or nil.
func (s *linkSource) accepted(gen int, target *url.URL) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen != s.gen {
		return
	}
	s.worked = true
	if target != nil {
		s.target, s.targetExpires = target.String(), linkExpiry(target.Query())
	}
}

// refused stops new connections from using a link the server turned down.
func (s *linkSource) refused(gen int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen == s.gen {
		s.rejected = true
	}
}

// serverTime corrects for a laptop clock that is wrong.
func (s *linkSource) serverTime(t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.skew = time.Until(t)
}

// expired reports whether a new connection with this link would be refused.
func (s *linkSource) expired() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rejected || s.past(s.link.expiresAt) && !s.targetWorks()
}

func (s *linkSource) past(expiry time.Time) bool {
	return !expiry.IsZero() && time.Now().Add(s.skew).After(expiry.Add(-2*time.Second))
}

// replace gets a new link unless another connection already replaced
// generation gen. Only one replacement runs at a time, and when it fails, that
// is the answer for everyone who was waiting for it.
func (s *linkSource) replace(ctx context.Context, gen int) (err error) {
	s.mu.Lock()
	failures := s.failures
	s.mu.Unlock()
	s.renewing.Lock()
	defer s.renewing.Unlock()

	s.mu.Lock()
	if s.gen != gen {
		s.mu.Unlock()
		return nil
	}
	if s.failures != failures {
		defer s.mu.Unlock()
		return s.failed
	}
	defer func() {
		if err != nil {
			s.mu.Lock()
			s.failures, s.failed = s.failures+1, err
			s.mu.Unlock()
		}
	}()
	s.rejected = true
	refusedWhileFresh := s.gen > 0 && !s.worked && !s.past(s.link.expiresAt)
	old := s.link
	s.mu.Unlock()
	if refusedWhileFresh {
		return errors.New("the server refused the new link too, so you may not have access to this file")
	}

	for i := 0; i < len(s.renewers); i++ {
		raw, err := s.renewers[i].renew(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errNoNewLink) {
			return err
		}
		if err != nil {
			s.say("%s.", strings.TrimSuffix(err.Error(), "."))
			continue
		}
		link, err := parseLink(raw)
		if err == nil {
			err = link.mayReplace(old)
		}
		if err != nil {
			s.say("%s.", err)
			switch s.renewers[i].(type) {
			case promptRenewer, *pageDownload:
				i-- // let the person try again
			}
			continue
		}
		s.mu.Lock()
		s.link, s.gen, s.worked, s.rejected, s.target = link, s.gen+1, false, false, ""
		s.mu.Unlock()
		s.say("Got a new link. Carrying on.")
		return nil
	}
	return errNoNewLink
}
