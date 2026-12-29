package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeS3 behaves like S3 with a presigned link: a request that starts after
// the link expired gets 403, but one already running is allowed to finish.
type fakeS3 struct {
	*httptest.Server
	data     []byte
	etag     string
	noRanges bool
	rate     func(conn int) int // bytes per second, 0 for no limit
	fault    func(conn int, sent int) string

	mu      sync.Mutex
	expires map[string]time.Time
	limit   int // connections before the link dies, 0 for no limit
	conns   int
	refused int
}

func newFakeS3(t *testing.T, size int) *fakeS3 {
	s := &fakeS3{data: make([]byte, size), etag: `"v1-2"`, expires: map[string]time.Time{}}
	rand.New(rand.NewSource(1)).Read(s.data)
	copy(s.data, "PGDMP")
	s.Server = httptest.NewServer(s)
	t.Cleanup(func() { s.CloseClientConnections(); s.Close() })
	return s
}

func (s *fakeS3) newLink(life time.Duration) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := strconv.Itoa(len(s.expires))
	s.expires[id] = time.Now().Add(life)
	// The age in the link is only a hint; the server above decides.
	return fmt.Sprintf("%s/my-app/backup.bin?id=%s&X-Amz-Date=%s&X-Amz-Expires=%d", s.URL, id,
		time.Now().UTC().Format("20060102T150405Z"), int(life.Seconds())+2)
}

func (s *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	ok := r.Method == http.MethodGet && time.Now().Before(s.expires[r.URL.Query().Get("id")]) &&
		(s.limit == 0 || s.conns < s.limit)
	conn := s.conns
	if ok {
		s.conns++
	} else {
		s.refused++
	}
	etag, speed := s.etag, s.rate
	s.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	from, to := 0, len(s.data)-1
	w.Header().Set("ETag", etag)
	status := http.StatusOK
	if h := r.Header.Get("Range"); h != "" && !s.noRanges {
		fmt.Sscanf(h, "bytes=%d-%d", &from, &to)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(s.data)))
		status = http.StatusPartialContent
	}
	w.Header().Set("Content-Length", strconv.Itoa(to-from+1))
	w.WriteHeader(status)
	rate := 0
	if speed != nil {
		rate = speed(conn)
	}
	for sent := 0; from <= to; {
		if s.fault != nil {
			switch s.fault(conn, sent) {
			case "drop":
				panic(http.ErrAbortHandler)
			case "stall":
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
		}
		n := min(32<<10, to-from+1)
		if _, err := w.Write(s.data[from : from+n]); err != nil {
			return
		}
		from, sent = from+n, sent+n
		if rate > 0 {
			w.(http.Flusher).Flush()
			time.Sleep(time.Duration(n) * time.Second / time.Duration(rate))
		}
	}
}

func (s *fakeS3) counts() (conns, refused int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns, s.refused
}

type renewFunc func(context.Context) (string, error)

func (f renewFunc) renew(ctx context.Context) (string, error) { return f(ctx) }

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *safeBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

func testJob(t *testing.T, link string, dir string, renewers ...renewer) (job, *safeBuffer) {
	t.Helper()
	l, err := parseLink(link)
	if err != nil {
		t.Fatal(err)
	}
	log := &safeBuffer{}
	scr := &screen{out: log}
	return job{
		opt: options{connections: 8, minPiece: 64 << 10, stall: time.Second,
			worthALink: 100 * time.Millisecond, maxFailures: 4, backoff: 5 * time.Millisecond},
		link:   &linkSource{link: l, say: scr.say, renewers: renewers},
		screen: scr,
		dest:   filepath.Join(dir, "backup.bin"),
	}, log
}

func assertDownloaded(t *testing.T, j job, want []byte) {
	t.Helper()
	got, err := os.ReadFile(j.dest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("downloaded bytes differ from the original")
	}
	for _, p := range []string{j.partPath(), j.statePath()} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s was left behind", filepath.Base(p))
		}
	}
}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestDownload(t *testing.T) {
	for _, size := range []int{1, 1000, 64<<10 + 1, 5<<20 + 123} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			t.Parallel()
			s := newFakeS3(t, size)
			j, _ := testJob(t, s.newLink(time.Minute), t.TempDir())
			if err := j.run(testContext(t)); err != nil {
				t.Fatal(err)
			}
			assertDownloaded(t, j, s.data)
		})
	}
}

func TestIdleConnectionsHelpTheSlowOne(t *testing.T) {
	t.Parallel()
	s := newFakeS3(t, 8<<20)
	s.rate = func(conn int) int {
		if conn == 1 { // conn 0 is the probe
			return 128 << 10 // alone, its 1 MB piece would take 8 seconds
		}
		return 4 << 20
	}
	j, _ := testJob(t, s.newLink(time.Minute), t.TempDir())
	began := time.Now()
	if err := j.run(testContext(t)); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, j, s.data)
	if took := time.Since(began); took > 4*time.Second {
		t.Errorf("took %v, so the slow connection was not helped", took)
	}
}

func TestExpiredLinkIsRenewedAndSpeedReturns(t *testing.T) {
	t.Parallel()
	s := newFakeS3(t, 8<<20)
	s.rate = func(conn int) int {
		if conn >= 1 && conn <= 4 {
			return 128 << 10
		}
		return 4 << 20
	}
	renewals := 0
	j, _ := testJob(t, s.newLink(100*time.Millisecond), t.TempDir(), renewFunc(func(context.Context) (string, error) {
		renewals++
		return s.newLink(time.Minute), nil
	}))
	began := time.Now()
	if err := j.run(testContext(t)); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, j, s.data)
	if renewals != 1 {
		t.Errorf("%d renewals, want exactly 1", renewals)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("took %v, so speed did not come back", took)
	}
}

// A worker that wants a new link must name the one that expired. If it named a
// link that arrived in the meantime, that one would count as refused.
func TestNewLinkIsNotTakenForTheExpiredOne(t *testing.T) {
	for range 20000 {
		src := &linkSource{rejected: true}
		e := newEngine(options{connections: 2, minPiece: 1}, src, nil)
		e.pieces = []*piece{{end: 100, active: true}}
		e.open, e.speed = 1, 1
		replaced := make(chan struct{})
		go func() {
			defer close(replaced)
			src.mu.Lock()
			defer src.mu.Unlock()
			src.gen, src.rejected = 1, false
		}()
		p, gen := e.next(context.Background())
		<-replaced
		if p == nil && gen != 0 {
			t.Fatalf("asked to replace link %d, which had not expired", gen)
		}
	}
}

func TestLinkThatExpiredBeforeTheStart(t *testing.T) {
	t.Parallel()
	s := newFakeS3(t, 1<<20)
	j, _ := testJob(t, s.newLink(-time.Second), t.TempDir(), renewFunc(func(context.Context) (string, error) {
		return s.newLink(time.Minute), nil
	}))
	if err := j.run(testContext(t)); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, j, s.data)
}

func TestNoNewLinkStillFinishesOpenConnections(t *testing.T) {
	t.Parallel()
	s := newFakeS3(t, 4<<20)
	s.limit = 9 // the probe and one connection for each of the 8 pieces
	s.rate = func(conn int) int {
		for conn > 0 { // hold the data back until all of them are in
			if n, _ := s.counts(); n == s.limit {
				break
			}
			time.Sleep(time.Millisecond)
		}
		return (1 + conn%3) << 20
	}
	j, _ := testJob(t, s.newLink(time.Minute), t.TempDir(), renewFunc(func(context.Context) (string, error) {
		return "", errNoNewLink
	}))
	if err := j.run(testContext(t)); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, j, s.data)
}

func TestAsksForANewLinkOnce(t *testing.T) {
	t.Parallel()
	s := newFakeS3(t, 8<<20)
	s.limit = 3 // the probe and two of the 8 pieces, so 6 connections are refused
	s.rate = func(int) int { return 2 << 20 }
	var asked atomic.Int32
	j, _ := testJob(t, s.newLink(time.Minute), t.TempDir(), renewFunc(func(context.Context) (string, error) {
		asked.Add(1)
		time.Sleep(200 * time.Millisecond) // the person reads the question, and presses Enter
		return "", errNoNewLink
	}))
	if err := j.run(testContext(t)); !errors.Is(err, errNoNewLink) {
		t.Fatalf("got %v, want errNoNewLink", err)
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("asked %d times, want once", n)
	}
	// A link that is needed later is worth another question.
	if err := j.link.replace(testContext(t), 0); !errors.Is(err, errNoNewLink) || asked.Load() != 2 {
		t.Errorf("got %v after %d questions, want a second question", err, asked.Load())
	}
}

func TestSplitOnlyTakesEffectWhenAccepted(t *testing.T) {
	first := &piece{pos: 0, end: 100, active: true}
	e := &engine{opt: options{connections: 2, minPiece: 10}, pieces: []*piece{first}}
	taken := e.split(first)
	if first.end != 100 || len(e.pieces) != 1 || e.slowest() != nil {
		t.Fatalf("changed before the server accepted: %+v", first)
	}
	if !e.accept(taken) || first.end != 50 || taken.pos != 50 || taken.end != 100 || e.leftLocked() != 100 {
		t.Fatalf("wrong split: %+v %+v", first, taken)
	}
	late := e.split(first)
	first.pos = 40 // past the point where the split was planned
	if e.accept(late) || first.end != 50 {
		t.Fatalf("split something already downloaded: %+v", first)
	}
}

func TestStopAndResume(t *testing.T) {
	t.Parallel()
	s := newFakeS3(t, 8<<20)
	s.rate = func(int) int { return 1 << 20 }
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	s.fault = func(_, sent int) string {
		if sent >= 512<<10 { // half of one piece
			cancel()
		}
		return ""
	}
	j, _ := testJob(t, s.newLink(time.Minute), dir)
	if err := j.run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want it to stop", err)
	}
	if _, err := os.Stat(j.dest); err == nil {
		t.Fatal("an unfinished file must not have the final name")
	}

	s.mu.Lock()
	s.rate = nil
	s.mu.Unlock()
	j, log := testJob(t, s.newLink(time.Minute), dir)
	if err := j.run(testContext(t)); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, j, s.data)
	if !strings.Contains(log.String(), "Resuming") {
		t.Errorf("did not resume:\n%s", log)
	}
}

func TestResumeStartsOverWhenTheFileChanged(t *testing.T) {
	t.Parallel()
	s := newFakeS3(t, 4<<20)
	s.rate = func(int) int { return 1 << 20 }
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	j, _ := testJob(t, s.newLink(time.Minute), dir)
	if err := j.run(ctx); err == nil {
		t.Fatal("expected it to stop")
	}
	s.CloseClientConnections()
	s2 := newFakeS3(t, 4<<20)
	s2.etag = `"v2-2"`
	for i := range s2.data {
		s2.data[i] ^= 0xff
	}
	j, _ = testJob(t, s2.newLink(time.Minute), dir)
	if err := j.run(testContext(t)); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, j, s2.data)
}

func TestDroppedAndStalledConnections(t *testing.T) {
	for _, fault := range []string{"drop", "stall"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			s := newFakeS3(t, 4<<20)
			s.fault = func(conn, sent int) string {
				if conn > 0 && conn%3 == 0 && sent >= 96<<10 {
					return fault
				}
				return ""
			}
			j, _ := testJob(t, s.newLink(time.Minute), t.TempDir())
			if err := j.run(testContext(t)); err != nil {
				t.Fatal(err)
			}
			assertDownloaded(t, j, s.data)
		})
	}
}

func TestGivesUpWhenTheServerIsGone(t *testing.T) {
	t.Parallel()
	s := newFakeS3(t, 4<<20)
	s.fault = func(conn, _ int) string {
		if conn > 0 {
			return "drop"
		}
		return ""
	}
	j, _ := testJob(t, s.newLink(time.Minute), t.TempDir())
	err := j.run(testContext(t))
	if err == nil || !strings.Contains(err.Error(), "keeps failing") {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error(), "X-Amz") {
		t.Errorf("the error shows the link: %v", err)
	}
}

func TestServerWithoutRanges(t *testing.T) {
	t.Parallel()
	s := newFakeS3(t, 3<<20)
	s.noRanges = true
	j, _ := testJob(t, s.newLink(time.Minute), t.TempDir())
	if err := j.run(testContext(t)); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, j, s.data)
}

func TestExistingFile(t *testing.T) {
	t.Parallel()
	s := newFakeS3(t, 1<<20)
	dir := t.TempDir()
	j, _ := testJob(t, s.newLink(time.Minute), dir)
	os.WriteFile(j.dest, []byte("mine"), 0o600)
	if err := j.run(testContext(t)); err == nil {
		t.Fatal("replaced an existing file without --force")
	}
	if got, _ := os.ReadFile(j.dest); string(got) != "mine" {
		t.Fatal("the existing file was changed")
	}
	j.force = true
	if err := j.run(testContext(t)); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, j, s.data)
}

func TestOneEdlForEachFile(t *testing.T) {
	s := newFakeS3(t, 1<<20)
	j, _ := testJob(t, s.newLink(time.Minute), t.TempDir())
	other, err := os.Create(j.partPath())
	if err != nil {
		t.Fatal(err)
	}
	if !lockFile(other) {
		t.Fatal("could not lock the file")
	}
	if err := j.run(testContext(t)); err == nil || !strings.Contains(err.Error(), "another edl") {
		t.Errorf("got %v while another edl has the file", err)
	}
	other.Close()
	if err := j.run(testContext(t)); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, j, s.data)
}

func TestReplaceRejectsALinkForAnotherFile(t *testing.T) {
	s := newFakeS3(t, 1000)
	j, log := testJob(t, s.newLink(-time.Second), t.TempDir(), renewFunc(func(context.Context) (string, error) {
		return "https://example.com/other-app/other.dump", nil
	}))
	if err := j.run(testContext(t)); !errors.Is(err, errNoNewLink) {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(log.String(), "different file") {
		t.Errorf("log: %s", log)
	}
}

func TestPromptLetsYouTryAgain(t *testing.T) {
	s := newFakeS3(t, 1<<20)
	in := strings.NewReader("oops\n" + s.newLink(time.Minute) + "\n")
	scr := &screen{out: io.Discard}
	j, _ := testJob(t, s.newLink(-time.Second), t.TempDir(), promptRenewer{lines: &lineReader{src: in}, ask: scr.ask})
	if err := j.run(testContext(t)); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, j, s.data)
}

func TestHerokuRenewer(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = auth:whoami ]; then exit 0; fi
echo "$@" > "` + dir + `/args"
printf 'Running...\r\nURL: https://b.s3.amazonaws.com/my-app/x.dump?sig=1\r\nExpires in: 1 minute\r\n'
`
	name := "heroku"
	if runtime.GOOS == "windows" {
		name = "heroku.cmd"
		script = "@echo off\r\nif \"%~1\"==\"auth:whoami\" exit /b 0\r\n" +
			"echo %*> \"" + dir + "\\args\"\r\n" +
			"echo Running...\r\necho URL: https://b.s3.amazonaws.com/my-app/x.dump?sig=1\r\necho Expires in: 1 minute\r\n"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	h := herokuRenewer{app: "my-app", key: "my-app/x.dump", say: func(string, ...any) {}}
	got, err := h.renew(testContext(t))
	if err != nil || got != "https://b.s3.amazonaws.com/my-app/x.dump?sig=1" {
		t.Fatalf("got %q, %v", got, err)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if want := "run --exit-code BACKUP_FILE_PATH=my-app/x.dump bundle exec rake db_backups:download_url --app my-app"; strings.TrimSpace(string(args)) != want {
		t.Errorf("ran %q", args)
	}
	h.key = "my-app/x;reboot.dump"
	if _, err := h.renew(testContext(t)); err == nil {
		t.Error("accepted a backup path with shell characters")
	}
}

func TestCommandLine(t *testing.T) {
	s := newFakeS3(t, 1<<20)
	dir := t.TempDir()
	null, _ := os.Open(os.DevNull)
	defer null.Close()
	out, _ := os.Create(filepath.Join(dir, "log"))
	defer out.Close()
	// Options may come after the link.
	if code := run(testContext(t), []string{s.newLink(time.Minute), "--no-heroku", "-o", filepath.Join(dir, "new", "a.bin")}, null, out); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "new", "a.bin")); !bytes.Equal(got, s.data) {
		t.Error("wrong contents")
	}
	for _, bad := range [][]string{{"nonsense"}, {"-c", "0", "https://a.b/c"}, {"--app", "x;y", "https://a.b/c"}, {"https://a.b/c", "https://a.b/d"}, {}} {
		if run(testContext(t), bad, null, out) == 0 {
			t.Errorf("accepted %q", bad)
		}
	}
}
