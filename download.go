package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	Key  string     `json:"key"`
	Todo [][2]int64 `json:"todo"`
}

type job struct {
	opt    options
	link   *linkSource
	screen *screen
	dest   string // final path
	force  bool
}

func (j job) partPath() string  { return j.dest + ".part" }
func (j job) statePath() string { return j.dest + ".part.json" }

func (j job) run(ctx context.Context) error {
	e := newEngine(j.opt, j.link, j.screen.say)
	remote, err := e.probe(ctx)
	if err != nil {
		return err
	}
	if remote.Size <= 0 {
		return errors.New("the server did not say how big the file is")
	}
	e.remote = remote

	if info, err := os.Stat(j.dest); err == nil && !j.force {
		if info.Size() == remote.Size {
			j.screen.say("Already downloaded: %s", j.dest)
			return nil
		}
		return fmt.Errorf("%s already exists with a different size (use --force to replace it)", j.dest)
	}

	part, err := os.OpenFile(j.partPath(), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer part.Close()
	if err := syscall.Flock(int(part.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("another bdl is already downloading this file")
	}

	e.pieces = j.loadPieces(remote, part)
	if e.pieces == nil {
		e.pieces = evenPieces(remote.Size, j.opt)
		if err := part.Truncate(0); err != nil {
			return err
		}
	}
	left := e.left()
	if free, ok := freeSpace(filepath.Dir(j.dest)); ok && free < left {
		return fmt.Errorf("not enough disk space: %s needed, %s free", bytesText(left), bytesText(free))
	}
	if err := part.Truncate(remote.Size); err != nil {
		return err
	}

	connections := j.opt.connections
	if !remote.ranges {
		connections = 1
	}
	j.screen.say("%s   %s   %d connections", filepath.Base(j.dest), bytesText(remote.Size), connections)
	if left < remote.Size {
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
		if errors.Is(err, errChanged) || !remote.ranges {
			os.Remove(j.statePath())
			os.Remove(j.partPath())
		} else if saveErr := j.saveState(e, part, remote); saveErr != nil {
			j.screen.say("Could not save progress: %v", saveErr)
		}
		return err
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

// watch draws progress and saves the resume file until it is stopped.
func (j job) watch(e *engine, part *os.File, remote remoteFile) (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		draw, save := time.NewTicker(250*time.Millisecond), time.NewTicker(10*time.Second)
		defer draw.Stop()
		defer save.Stop()
		for {
			select {
			case <-draw.C:
				left, speed, open, _ := e.status()
				j.screen.progress(remote.Size, left, speed, open)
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

func (j job) saveState(e *engine, part *os.File, remote remoteFile) error {
	// Order matters: note what is missing first, then flush. Data written in
	// between is fetched twice at worst, and never assumed to be there.
	_, _, _, todo := e.status()
	if err := part.Sync(); err != nil {
		return err
	}
	key := j.link.key()
	data, err := json.Marshal(resumeFile{remoteFile: remote, Key: key, Todo: todo})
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
func (j job) loadPieces(remote remoteFile, part *os.File) []*piece {
	data, err := os.ReadFile(j.statePath())
	if err != nil || !remote.ranges {
		return nil
	}
	var r resumeFile
	info, statErr := part.Stat()
	key := j.link.key()
	if json.Unmarshal(data, &r) != nil || statErr != nil || info.Size() != remote.Size ||
		r.Size != remote.Size || r.ETag != remote.ETag || r.Key != key {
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
func (j job) check(f *os.File, remote remoteFile) error {
	if info, err := f.Stat(); err != nil || info.Size() != remote.Size {
		return errors.New("the downloaded file has the wrong size")
	}
	// S3 uses the MD5 as ETag for files uploaded in one go, unless KMS is on.
	onS3 := strings.HasSuffix(j.link.host(), ".amazonaws.com")
	if onS3 && plainMD5.MatchString(remote.ETag) && (remote.encryption == "" || remote.encryption == "AES256") {
		sum := md5.New()
		if _, err := io.Copy(sum, io.NewSectionReader(f, 0, remote.Size)); err != nil {
			return err
		}
		if hex.EncodeToString(sum.Sum(nil)) != strings.Trim(remote.ETag, `"`) {
			return errors.New("the downloaded file is damaged (checksum mismatch), please run bdl again")
		}
	}
	if !strings.HasSuffix(j.dest, ".dump") {
		return nil
	}
	magic := make([]byte, 5)
	if _, err := f.ReadAt(magic, 0); err != nil || !bytes.Equal(magic, []byte("PGDMP")) {
		j.screen.say("Warning: this does not look like a pg_dump custom-format file.")
		return nil
	}
	if _, err := exec.LookPath("pg_restore"); err == nil {
		if exec.Command("pg_restore", "--list", f.Name()).Run() != nil {
			j.screen.say("Warning: pg_restore cannot read this dump. Your PostgreSQL tools may be older than the server's.")
		}
	}
	return nil
}

// runSingle is for servers that cannot send parts of a file.
func (e *engine) runSingle(ctx context.Context, out *os.File) error {
	p := &piece{end: e.remote.Size, active: true, began: time.Now()}
	e.mu.Lock()
	e.pieces = []*piece{p}
	e.mu.Unlock()
	resp, _, err := e.get(ctx, 0, 0)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	buf := make([]byte, 256<<10)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if p.pos+int64(n) > p.end {
				return errChanged
			}
			if _, err := out.WriteAt(buf[:n], p.pos); err != nil {
				return err
			}
			e.mu.Lock()
			p.pos += int64(n)
			e.speed = p.rate()
			e.mu.Unlock()
		}
		if readErr == io.EOF && p.left() == 0 {
			return nil
		}
		if readErr != nil {
			return withoutLink(readErr)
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
