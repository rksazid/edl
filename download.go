package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// resumeFile sits next to the partial download and says what is missing.
type resumeFile struct {
	remoteFile
	Site string     `json:"site"`
	Key  string     `json:"key"`
	Todo [][2]int64 `json:"todo"`
}

type job struct {
	opt    options
	link   *linkSource
	screen display
	output string // file or folder to save to, empty for the usual place
	dest   string // final path; worked out from output when empty
	sha256 string // expected checksum in lower-case hex, if known
	force  bool
	first  fileLink // the link that the download started with; later ones are for the same site
}

func (j *job) partPath() string  { return j.dest + ".part" }
func (j *job) statePath() string { return j.dest + ".part.json" }

func (j *job) run(ctx context.Context) error {
	e := newEngine(j.opt, j.link, j.screen.say)
	remote, err := e.probe(ctx)
	if err != nil {
		return err
	}
	if remote.Size == 0 {
		return errors.New("the file on the server is empty")
	}
	e.remote = remote
	link, _ := j.link.current()
	j.first = link
	if j.dest == "" {
		if j.dest, err = destination(j.output, remote.name); err != nil {
			return err
		}
		// --force is for a file the person knows about, not one the server picks.
		chosen, _ := filepath.Abs(j.output)
		if _, err := os.Stat(j.dest); err == nil && j.force && chosen != j.dest && remote.name != link.fileName {
			return fmt.Errorf("%s already exists, and the server chose that name (use -o with a file name to replace it)", j.dest)
		}
	}

	if info, err := os.Stat(j.dest); err == nil && !j.force {
		return j.existing(info, remote)
	}

	part, err := os.OpenFile(j.partPath(), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer part.Close()
	if err := syscall.Flock(int(part.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("another edl is already downloading this file")
	}

	e.pieces = j.loadPieces(remote, part)
	if e.pieces == nil {
		e.pieces = evenPieces(remote.Size, j.opt)
		if err := part.Truncate(0); err != nil {
			return err
		}
	}
	left := max(e.left(), 0)
	if free, ok := freeSpace(filepath.Dir(j.dest)); ok && free < left {
		return fmt.Errorf("not enough disk space: %s needed, %s free", bytesText(left), bytesText(free))
	}
	if err := part.Truncate(max(remote.Size, 0)); err != nil {
		return err
	}

	j.screen.file(j.dest, remote.Size)
	if ext := strings.ToLower(filepath.Ext(j.dest)); remote.webPage && ext != ".html" && ext != ".htm" {
		j.screen.say("Warning: the server sent a web page, not a file. The link may need a login.")
	}
	if !remote.ranges {
		j.screen.say("This server only allows one connection, and cannot resume.")
	} else if left < remote.Size {
		j.screen.say("Resuming: %s already here.", bytesText(remote.Size-left))
	}

	began := time.Now()
	stopWatching := j.watch(e, part, remote)
	if remote.ranges {
		err = e.run(ctx, part)
	} else {
		err = e.runSingle(ctx, part)
	}
	stopWatching()
	if err != nil {
		// Progress is kept even when the file seems to have changed: the new
		// link may have been the wrong one, and resuming compares again.
		if !remote.ranges {
			os.Remove(j.statePath())
			os.Remove(j.partPath())
		} else if saveErr := j.saveState(e, part, remote); saveErr != nil {
			j.screen.say("Could not save progress: %v", saveErr)
		}
		return err
	}

	if remote.Size < 0 {
		remote.Size = e.remote.Size
		left = remote.Size
	}
	if err := j.check(part, remote); err != nil {
		os.Remove(j.statePath()) // the next run must start over
		return err
	}
	if err := part.Sync(); err != nil {
		return err
	}
	if err := os.Rename(j.partPath(), j.dest); err != nil {
		return err
	}
	os.Remove(j.statePath())
	took := time.Since(began)
	j.screen.say("Saved to %s", j.dest)
	j.screen.say("%s in %s (%s/s)", bytesText(left), short(took), bytesText(int64(float64(left)/took.Seconds())))
	return nil
}

// failure says in words why the download did not finish. again is how to
// continue it: "run edl again" on the command line.
func (j *job) failure(err error, stopped bool, again string) string {
	partial := ""
	if _, statErr := os.Stat(j.statePath()); j.dest != "" && statErr == nil {
		partial = " Progress is saved: " + again + " with a link to the same file to continue."
	}
	switch {
	case stopped:
		return "stopped." + partial
	case errors.Is(err, errNoNewLink):
		return "the server refused the link. It may have expired, or need a login." + partial
	}
	return fmt.Sprintf("%v.%s", err, partial)
}

// existing decides what to do about a file that is already there.
func (j *job) existing(info os.FileInfo, remote remoteFile) error {
	if info.Size() != remote.Size {
		return fmt.Errorf("%s already exists and is not the same size (use --force to replace it, or -o to choose another name)", j.dest)
	}
	if j.sha256 != "" {
		f, err := os.Open(j.dest)
		if err != nil {
			return err
		}
		defer f.Close()
		if err := matches(f, sha256.New(), j.sha256); err != nil {
			return fmt.Errorf("%s already exists, but %w (use --force to replace it)", j.dest, err)
		}
	}
	j.screen.say("Already downloaded: %s", j.dest)
	return nil
}

// watch draws progress and saves the resume file until it is stopped.
func (j *job) watch(e *engine, part *os.File, remote remoteFile) (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		draw, save := time.NewTicker(250*time.Millisecond), time.NewTicker(10*time.Second)
		defer draw.Stop()
		defer save.Stop()
		for {
			select {
			case <-draw.C:
				left, speed, open, todo := e.status()
				j.screen.progress(remote.Size, left, speed, open, todo)
			case <-save.C:
				if remote.ranges {
					_ = j.saveState(e, part, remote) // tried again shortly, and on exit
				}
			case <-quit:
				return
			}
		}
	}()
	return func() { close(quit); <-done }
}

func (j *job) saveState(e *engine, part *os.File, remote remoteFile) error {
	// Order matters: note what is missing first, then flush. Data written in
	// between is fetched twice at worst, and never assumed to be there.
	_, _, _, todo := e.status()
	if err := part.Sync(); err != nil {
		return err
	}
	data, err := json.Marshal(resumeFile{remoteFile: remote, Site: j.first.site, Key: j.first.key, Todo: todo})
	if err != nil {
		return err
	}
	tmp := j.statePath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, j.statePath())
}

// loadPieces returns nil when there is nothing usable to resume from.
func (j *job) loadPieces(remote remoteFile, part *os.File) []*piece {
	data, err := os.ReadFile(j.statePath())
	if err != nil || !remote.ranges {
		return nil
	}
	var r resumeFile
	info, statErr := part.Stat()
	readErr := json.Unmarshal(data, &r)
	link, _ := j.link.current()
	now := http.Header{"Etag": {remote.ETag}, "Last-Modified": {remote.Modified}}
	// Another site could copy the version, so the site must be the same. Without
	// a version to compare, the path must be too.
	sameLink := r.Site == link.site && (r.Key == link.key || !link.onS3 && remote.ETag+remote.Modified != "")
	if readErr != nil || statErr != nil || info.Size() != remote.Size ||
		!r.sameVersion(remote.Size, now, link.onS3) || !sameLink {
		j.screen.say("The partial download is from a different file, so starting over.")
		return nil
	}
	ps := []*piece{}
	for _, t := range r.Todo {
		if t[0] < 0 || t[0] >= t[1] || t[1] > remote.Size {
			return nil
		}
		ps = append(ps, &piece{pos: t[0], end: t[1]})
	}
	return ps
}

var plainMD5 = regexp.MustCompile(`^"[0-9a-f]{32}"$`)

// check makes sure the file is what the server has, as far as can be told.
func (j *job) check(f *os.File, remote remoteFile) error {
	if info, err := f.Stat(); err != nil || info.Size() != remote.Size {
		return errors.New("the downloaded file has the wrong size")
	}
	if j.sha256 != "" {
		if err := matches(f, sha256.New(), j.sha256); err != nil {
			return fmt.Errorf("the downloaded file is not the expected one: %w", err)
		}
	}
	link, _ := j.link.current()
	// S3 uses the MD5 as ETag for files uploaded in one go, unless KMS is on.
	if link.onS3 && plainMD5.MatchString(remote.ETag) && (remote.encryption == "" || remote.encryption == "AES256") {
		if err := matches(f, md5.New(), strings.Trim(remote.ETag, `"`)); err != nil {
			return fmt.Errorf("the downloaded file is damaged: %w, please run edl again", err)
		}
	}
	if !strings.HasSuffix(j.dest, ".dump") {
		return nil
	}
	magic := make([]byte, 5)
	if _, err := f.ReadAt(magic, 0); err != nil || !bytes.Equal(magic, []byte("PGDMP")) {
		if link.herokuApp() != "" { // other programs make .dump files too
			j.screen.say("Warning: this does not look like a pg_dump custom-format file.")
		}
		return nil
	}
	if _, err := exec.LookPath("pg_restore"); err == nil {
		if exec.Command("pg_restore", "--list", f.Name()).Run() != nil {
			j.screen.say("Warning: pg_restore cannot read this dump. Your PostgreSQL tools may be older than the server's.")
		}
	}
	return nil
}

// matches compares the checksum of a whole file with the expected one.
func matches(f *os.File, sum hash.Hash, want string) error {
	if _, err := io.Copy(sum, io.NewSectionReader(f, 0, math.MaxInt64)); err != nil {
		return err
	}
	if hex.EncodeToString(sum.Sum(nil)) != want {
		return errors.New("its checksum does not match")
	}
	return nil
}

// runSingle is for servers that cannot send parts of a file. A lost connection
// means starting from the first byte.
func (e *engine) runSingle(ctx context.Context, out *os.File) error {
	for failures := 0; ; {
		gen, err := e.fetchWhole(ctx, out)
		var status statusError
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, errRefused):
			if err := e.link.replace(ctx, gen); err != nil {
				return err
			}
			continue
		case errors.Is(err, errChanged), errors.As(err, &status) && status.permanent(), isDiskError(err):
			return err
		}
		if failures++; failures > e.opt.maxFailures {
			return fmt.Errorf("the connection keeps failing: %w", err)
		}
		e.say("The connection failed (%v). Starting over...", err)
		select {
		case <-time.After(max(e.pause(failures), status.retryAfter)):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (e *engine) fetchWhole(ctx context.Context, out *os.File) (gen int, err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	p := &piece{end: max(e.remote.Size, 0), active: true}
	e.mu.Lock()
	e.pieces, e.speed = []*piece{p}, 0
	e.mu.Unlock()
	// An earlier try may have written more than this one will.
	if err := out.Truncate(0); err != nil {
		return 0, diskError{err}
	}
	resp, gen, err := e.get(ctx, 0, 0)
	if err != nil {
		return gen, err
	}
	defer resp.Body.Close()
	if resp.ContentLength >= 0 && e.remote.Size >= 0 && resp.ContentLength != e.remote.Size {
		return gen, errChanged
	}

	e.mu.Lock()
	p.began = time.Now()
	e.mu.Unlock()
	watchdog := time.AfterFunc(e.opt.stall, func() { cancel(errStalled) })
	defer watchdog.Stop()
	buf := make([]byte, 256<<10)
	for pos := int64(0); ; {
		n, readErr := resp.Body.Read(buf)
		watchdog.Reset(e.opt.stall)
		if n > 0 {
			if e.remote.Size >= 0 && pos+int64(n) > e.remote.Size {
				return gen, errChanged
			}
			if _, err := out.WriteAt(buf[:n], pos); err != nil {
				return gen, diskError{err}
			}
			pos += int64(n)
			e.mu.Lock()
			p.pos = pos
			e.speed = p.rate()
			e.mu.Unlock()
		}
		switch {
		case readErr == io.EOF && e.remote.Size < 0:
			if resp.ContentLength < 0 && len(resp.TransferEncoding) == 0 {
				e.say("Warning: the server did not say where the file ends, so edl cannot tell if it is complete.")
			}
			e.remote.Size = pos
			return gen, nil
		case readErr == io.EOF && pos == e.remote.Size:
			return gen, nil
		case readErr == io.EOF:
			return gen, io.ErrUnexpectedEOF
		case readErr != nil:
			return gen, readError(ctx, readErr)
		}
	}
}

func freeSpace(dir string) (int64, bool) {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0, false
	}
	return int64(uint64(st.Bavail) * uint64(st.Bsize)), true
}
