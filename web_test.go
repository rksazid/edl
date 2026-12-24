package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// webServer is an ordinary web server, with the habits real ones have.
type webServer struct {
	*httptest.Server
	data     []byte
	noRanges bool
	noSize   bool
	rate     int                                                      // bytes per second for each connection, 0 for no limit
	allow    int                                                      // connections at once, 0 for no limit
	first    func(n int, w http.ResponseWriter, r *http.Request) bool // true when it answered request n itself
	cut      func(n int) (at int, how string)                         // "drop" or "stall" request n after some bytes

	mu       sync.Mutex
	requests int
	busy     int // requests turned away because of allow
	open     int
	peak     int
}

func newWebServer(t *testing.T, size int) *webServer {
	s := &webServer{data: make([]byte, size)}
	rand.New(rand.NewSource(2)).Read(s.data)
	s.Server = httptest.NewServer(s)
	t.Cleanup(func() { s.CloseClientConnections(); s.Close() })
	return s
}

func (s *webServer) link() string { return s.URL + "/files/backup.bin" }

func (s *webServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	n := s.requests // request 0 is the probe
	s.requests++
	s.mu.Unlock()
	if s.first != nil && s.first(n, w, r) {
		return
	}
	s.mu.Lock()
	if s.allow > 0 && s.open >= s.allow {
		s.busy++
		s.mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	s.open++
	s.peak = max(s.peak, s.open)
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.open--; s.mu.Unlock() }()

	from, to, status := 0, len(s.data)-1, http.StatusOK
	if h := r.Header.Get("Range"); h != "" && !s.noRanges {
		fmt.Sscanf(h, "bytes=%d-%d", &from, &to)
		if to = min(to, len(s.data)-1); from > to {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(s.data)))
		status = http.StatusPartialContent
	}
	if !s.noSize {
		w.Header().Set("Content-Length", fmt.Sprint(to-from+1))
	}
	w.WriteHeader(status)
	at, how := -1, ""
	if s.cut != nil {
		at, how = s.cut(n)
	}
	for sent := 0; from <= to; {
		if how != "" && sent >= at {
			w.(http.Flusher).Flush()
			if how == "stall" {
				<-r.Context().Done()
				return
			}
			panic(http.ErrAbortHandler)
		}
		size := min(32<<10, to-from+1)
		if _, err := w.Write(s.data[from : from+size]); err != nil {
			return
		}
		from, sent = from+size, sent+size
		if s.rate > 0 || s.noSize {
			w.(http.Flusher).Flush()
		}
		if s.rate > 0 {
			time.Sleep(time.Duration(size) * time.Second / time.Duration(s.rate))
		}
	}
}

func download(t *testing.T, s *webServer, renewers ...renewer) *safeBuffer {
	t.Helper()
	j, log := testJob(t, s.link(), t.TempDir(), renewers...)
	if err := j.run(testContext(t)); err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	assertDownloaded(t, j, s.data)
	return log
}

func TestServerThatAllowsFewConnections(t *testing.T) {
	t.Parallel()
	s := newWebServer(t, 4<<20)
	s.rate, s.allow = 512<<10, 3
	download(t, s)
	if s.busy > 40 {
		t.Errorf("%d requests turned away, so it kept pushing", s.busy)
	}
}

func TestWaitsAsLongAsTheServerAsks(t *testing.T) {
	t.Parallel()
	s := newWebServer(t, 1<<20)
	var mu sync.Mutex
	var asked time.Time
	early := 0
	s.first = func(n int, w http.ResponseWriter, _ *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if n == 0 {
			return false
		}
		if asked.IsZero() {
			asked = time.Now()
		}
		since := time.Since(asked)
		if since >= 900*time.Millisecond {
			return false
		}
		if since > 200*time.Millisecond { // later than the first round
			early++
		}
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	download(t, s)
	if early > 0 {
		t.Errorf("%d requests came before the server wanted them", early)
	}
}

func TestSpeedComesBackAfterAnOutage(t *testing.T) {
	t.Parallel()
	s := newWebServer(t, 6<<20)
	s.rate = 512 << 10
	began := time.Now()
	s.first = func(n int, w http.ResponseWriter, _ *http.Request) bool {
		if n == 0 || time.Since(began) > time.Second {
			return false
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	}
	download(t, s)
	if s.peak < 6 {
		t.Errorf("only %d connections after the outage, want about 8", s.peak)
	}
}

func TestAddsConnectionsOnlyWhileThatHelps(t *testing.T) {
	// speed is what the network gives for a number of connections.
	grow := func(speed func(conns int) float64) int {
		opt := options{connections: 16, maxConnections: 32, growEvery: 4 * time.Second}
		e := newEngine(opt, &linkSource{}, nil)
		now, received := time.Now(), 0.0
		for range 120 { // one minute
			now = now.Add(500 * time.Millisecond)
			received += speed(e.limit) / 2
			e.adjust(now, int64(received))
		}
		return e.limit
	}
	if n := grow(func(conns int) float64 { return float64(conns) * 1e6 }); n != 32 {
		t.Errorf("each connection adds speed: %d connections, want 32", n)
	}
	if n := grow(func(int) float64 { return 20e6 }); n != 20 {
		t.Errorf("the line is full: %d connections, want 20, one try more than 16", n)
	}
}

func TestLimitRecoversWhenTheServerIsLessBusy(t *testing.T) {
	e := newEngine(options{connections: 16, maxConnections: 32, growEvery: time.Second, regrow: 30 * time.Second}, &linkSource{}, nil)
	e.open = 3
	e.turnedAway(os.ErrDeadlineExceeded) // a bad network, not a busy server
	if e.limit != 16 || e.failures != 0 || e.growth.done {
		t.Fatalf("after a timeout: limit %d, failures %d", e.limit, e.failures)
	}
	e.turnedAway(statusError{code: 503})
	if e.limit != 3 || e.failures != 0 {
		t.Fatalf("limit %d, failures %d", e.limit, e.failures)
	}
	now := time.Now()
	for i, want := range []int{6, 12, 16, 16} {
		now = now.Add(31 * time.Second)
		if e.adjust(now, 0); e.limit != want {
			t.Errorf("step %d: limit %d, want %d", i, e.limit, want)
		}
	}
}

func TestMoreConnectionsForASlowServer(t *testing.T) {
	t.Parallel()
	s := newWebServer(t, 10<<20)
	s.rate = 512 << 10
	j, log := testJob(t, s.link(), t.TempDir())
	j.opt.connections, j.opt.maxConnections, j.opt.growEvery = 2, 8, time.Second
	if err := j.run(testContext(t)); err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	assertDownloaded(t, j, s.data)
	if s.peak <= 2 { // how far it goes is tested above, without a real clock
		t.Errorf("never more than %d connections", s.peak)
	}
}

func TestRetryAfter(t *testing.T) {
	for h, want := range map[string]time.Duration{
		"": 0, "7": 7 * time.Second, "-1": 0, "86400": 5 * time.Minute, "soon": 0,
		time.Now().Add(time.Hour).UTC().Format(http.TimeFormat): 5 * time.Minute,
	} {
		if got := retryAfter(h); got != want {
			t.Errorf("%q: %v, want %v", h, got, want)
		}
	}
}

func TestServerWithoutRangesStartsOver(t *testing.T) {
	for _, how := range []string{"drop", "stall"} {
		for _, noSize := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s noSize=%v", how, noSize), func(t *testing.T) {
				t.Parallel()
				s := newWebServer(t, 3<<20)
				s.noRanges, s.noSize = true, noSize
				s.cut = func(n int) (int, string) {
					if n == 1 {
						return 1 << 20, how
					}
					return 0, ""
				}
				download(t, s)
			})
		}
	}
}

func TestServerWithoutRangesRenewsTheLink(t *testing.T) {
	t.Parallel()
	s := newWebServer(t, 1<<20)
	s.noRanges = true
	s.first = func(n int, w http.ResponseWriter, _ *http.Request) bool {
		if n == 1 {
			w.WriteHeader(http.StatusForbidden)
		}
		return n == 1
	}
	download(t, s, renewFunc(func(context.Context) (string, error) { return s.link(), nil }))
}

func TestUnknownSize(t *testing.T) {
	t.Parallel()
	s := newWebServer(t, 3<<20+7)
	s.noRanges, s.noSize = true, true
	download(t, s)
}

func TestVersionChecks(t *testing.T) {
	old := time.Now().Add(-24 * time.Hour)
	for _, tt := range []struct {
		name    string
		header  func(n int, h http.Header)
		changed bool
	}{
		{"mirrors with their own ETags", func(n int, h http.Header) {
			h.Set("ETag", fmt.Sprintf(`"mirror-%d"`, n%2))
			h.Set("Last-Modified", old.UTC().Format(http.TimeFormat))
		}, false},
		{"another ETag and date", func(n int, h http.Header) {
			h.Set("ETag", fmt.Sprintf(`"v%d"`, min(n, 1)))
			h.Set("Last-Modified", old.Add(time.Duration(min(n, 1))*time.Hour).UTC().Format(http.TimeFormat))
		}, true},
		{"only a date, and it changed", func(n int, h http.Header) {
			h.Set("Last-Modified", old.Add(time.Duration(min(n, 1))*time.Hour).UTC().Format(http.TimeFormat))
		}, true},
		{"date is always now", func(n int, h http.Header) {
			h.Set("Last-Modified", time.Now().Add(time.Duration(n)*time.Second).UTC().Format(http.TimeFormat))
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newWebServer(t, 1<<20)
			s.first = func(n int, w http.ResponseWriter, _ *http.Request) bool { tt.header(n, w.Header()); return false }
			j, log := testJob(t, s.link(), t.TempDir())
			err := j.run(testContext(t))
			if tt.changed != errors.Is(err, errChanged) || (!tt.changed && err != nil) {
				t.Fatalf("got %v, want changed=%v\n%s", err, tt.changed, log)
			}
		})
	}
}

func TestRedirectIsFollowedOnce(t *testing.T) {
	t.Parallel()
	s := newWebServer(t, 4<<20)
	var mu sync.Mutex
	asked, dead := 0, false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		// The first address stops working after a few requests, as signed ones do.
		if r.URL.Query().Get("sig") == "1" {
			dead = dead || asked > 0 && r.Header.Get("Range") != "bytes=0-0"
			if dead {
				mu.Unlock()
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		mu.Unlock()
		s.ServeHTTP(w, r)
	}))
	defer target.Close()
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked++
		n := asked
		mu.Unlock()
		http.Redirect(w, r, fmt.Sprintf("%s/store/blob?sig=%d", target.URL, n), http.StatusFound)
	}))
	defer front.Close()

	j, log := testJob(t, front.URL+"/backup.bin", t.TempDir())
	if err := j.run(testContext(t)); err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	assertDownloaded(t, j, s.data)
	// One for the probe, and at most one per connection when the address dies
	// under all eight of them at once.
	if asked < 2 || asked > 9 {
		t.Errorf("asked for the redirect %d times", asked)
	}

	asked = 10 // addresses that keep working
	j, _ = testJob(t, front.URL+"/backup.bin", t.TempDir())
	if err := j.run(testContext(t)); err != nil {
		t.Fatal(err)
	}
	if asked != 11 {
		t.Errorf("asked for the redirect %d times, want once", asked-10)
	}
}

func TestFileNames(t *testing.T) {
	for _, tt := range []struct{ link, disposition, want string }{
		{"/files/a.zip", "", "a.zip"},
		{"/download?id=5", `attachment; filename="report 1.pdf"`, "report 1.pdf"},
		{"/download?id=5", `attachment; filename*=UTF-8''na%C3%AFve.txt`, "naïve.txt"},
		{"/?file=5", "", "download"},
		{"/moved", "", "real.tar.gz"},
		{"/files/a.zip", `attachment; filename="../../.zshrc"`, "a.zip"},
		{"/files/a.zip", `attachment; filename="..\\..\\evil.zip"`, "a.zip"},
		{"/files/a.zip", `attachment; filename=".."`, "a.zip"},
		{"/files/a.zip", `attachment; filename="b.zip.part.json"`, "a.zip"}, // would pass for saved progress
		{"/files/a.zip", `attachment; filename="b.zip.PART"`, "a.zip"},      // the same file on most Macs
		{"/files/a.zip", `attachment; filename="b.zip.Part.Json"`, "a.zip"},
		{"/files/a.zip", `attachment; filename*=UTF-8''b.zip.part.j%C5%BFon`, "a.zip"}, // an old form of s
		{"/files/a.zip", `attachment; filename="b.partial"`, "b.partial"},
		{"/files/a.zip", "attachment; filename*=UTF-8''x%1B%5B2J.zip", "a.zip"},
	} {
		t.Run(tt.want+" "+tt.disposition, func(t *testing.T) {
			s := newWebServer(t, 1000)
			s.first = func(_ int, w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/moved" {
					http.Redirect(w, r, "/dist/real.tar.gz", http.StatusFound)
					return true
				}
				if tt.disposition != "" {
					w.Header().Set("Content-Disposition", tt.disposition)
				}
				return false
			}
			dir := t.TempDir()
			code, log := runCLI(t, s.URL+tt.link, "-o", dir)
			var names []string
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				names = append(names, e.Name())
			}
			if code != 0 || len(names) != 1 || names[0] != tt.want {
				t.Errorf("exit %d, files %q, want %q\n%s", code, names, tt.want, log)
			}
		})
	}
}

// runCLI runs the whole program, without a person to answer questions.
func runCLI(t *testing.T, args ...string) (int, string) {
	t.Helper()
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	log := filepath.Join(t.TempDir(), "log")
	out, err := os.Create(log)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	code := run(testContext(t), args, in, out)
	text, _ := os.ReadFile(log)
	return code, string(text)
}

func TestLinkExpiry(t *testing.T) {
	want := time.Date(2026, 1, 2, 3, 5, 5, 0, time.UTC)
	for name, query := range map[string]string{
		"Google":              "X-Goog-Date=20260102T030405Z&X-Goog-Expires=60&X-Goog-Signature=a",
		"Azure":               "se=2026-01-02T03%3A05%3A05Z&sig=a",
		"CloudFront, old S3":  fmt.Sprintf("Expires=%d&Signature=a", want.Unix()),
		"not signed, a date":  "se=2026-01-02T03%3A05%3A05Z",
		"not signed, a stamp": fmt.Sprintf("Expires=%d", want.Unix()),
	} {
		l, err := parseLink("https://example.com/a.zip?" + query)
		if err != nil {
			t.Fatal(err)
		}
		if signed := !strings.HasPrefix(name, "not"); signed && !l.expiresAt.Equal(want) || !signed && !l.expiresAt.IsZero() {
			t.Errorf("%s: expires %v", name, l.expiresAt)
		}
	}
}

func TestSHA256(t *testing.T) {
	s := newWebServer(t, 1<<20)
	sum := sha256.Sum256(s.data)
	good, bad := hex.EncodeToString(sum[:]), strings.Repeat("0", 64)
	dir := t.TempDir()
	if code, _ := runCLI(t, s.link(), "-o", dir, "--sha256", bad); code == 0 {
		t.Error("accepted a file with the wrong checksum")
	}
	if _, err := os.Stat(filepath.Join(dir, "backup.bin")); err == nil {
		t.Error("a damaged file got the final name")
	}
	if code, log := runCLI(t, s.link(), "-o", dir, "--sha256", strings.ToUpper(good)); code != 0 {
		t.Errorf("refused a good file\n%s", log)
	}
	if code, _ := runCLI(t, s.link(), "-o", dir, "--sha256", bad); code == 0 {
		t.Error("an existing file with the wrong checksum counted as downloaded")
	}
	before := s.requests
	if code, _ := runCLI(t, s.link(), "-o", dir, "--sha256", "abc"); code == 0 || s.requests != before {
		t.Error("accepted something that is not a SHA-256")
	}
}

func TestPlainLinksHaveNothingToDoWithBackups(t *testing.T) {
	t.Setenv("PATH", "")
	s := newWebServer(t, 1000)
	if code, log := runCLI(t, s.URL+"/memory.dump", "-o", t.TempDir()); code != 0 || strings.Contains(log, "pg_dump") {
		t.Errorf("exit %d\n%s", code, log)
	}
	s.first = func(_ int, w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusForbidden)
		return true
	}
	if code, log := runCLI(t, s.link(), "-o", t.TempDir()); code == 0 || strings.Contains(log, "Heroku") || strings.Contains(log, "backup") {
		t.Errorf("exit %d\n%s", code, log)
	}
}

func TestWarnsAboutAWebPage(t *testing.T) {
	s := newWebServer(t, 1000)
	s.first = func(_ int, w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		return false
	}
	if _, log := runCLI(t, s.link(), "-o", t.TempDir()); !strings.Contains(log, "web page") {
		t.Errorf("no warning:\n%s", log)
	}
	if _, log := runCLI(t, s.URL+"/page.html", "-o", t.TempDir()); strings.Contains(log, "web page") {
		t.Errorf("warned about a page that was asked for:\n%s", log)
	}
}

// Some sites put the signature in the path, so a new link looks different.
func TestNewLinkWithAnotherPath(t *testing.T) {
	t.Parallel()
	s := newWebServer(t, 1<<20)
	s.first = func(_ int, w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("ETag", `"a"`)
		if strings.HasPrefix(r.URL.Path, "/files/") {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		return false
	}
	download(t, s, renewFunc(func(context.Context) (string, error) { return s.URL + "/token2/backup.bin", nil }))
}

func TestWrongNewLinkKeepsTheProgress(t *testing.T) {
	t.Parallel()
	s := newWebServer(t, 4<<20)
	s.rate = 1 << 20
	s.first = func(n int, w http.ResponseWriter, r *http.Request) bool {
		if r.URL.RawQuery == "id=2" { // another, shorter file with the same name
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return true
		}
		if n > 6 {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		return false
	}
	dir := t.TempDir()
	j, _ := testJob(t, s.link()+"?id=1", dir, renewFunc(func(context.Context) (string, error) {
		time.Sleep(200 * time.Millisecond)
		return s.link() + "?id=2", nil
	}))
	if err := j.run(testContext(t)); !errors.Is(err, errChanged) {
		t.Fatalf("got %v", err)
	}
	s.CloseClientConnections()
	s.first = nil
	j, log := testJob(t, s.link()+"?id=1", dir)
	if err := j.run(testContext(t)); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, j, s.data)
	if !strings.Contains(log.String(), "Resuming") {
		t.Errorf("the progress was lost:\n%s", log)
	}
}

func TestNewLinkMustBeForTheSameSite(t *testing.T) {
	const s3 = "https://b.s3.amazonaws.com/my-app/x.dump"
	for _, tt := range []struct {
		old, new string
		want     bool
	}{
		{s3, s3 + "?sig=2", true},
		{s3, "https://s3.us-east-1.amazonaws.com/b/my-app/x.dump", true}, // the same bucket, written differently
		{s3, "https://other.s3.amazonaws.com/my-app/x.dump", false},
		{s3, "https://example.com/my-app/x.dump", false},
		{s3, "http://b.s3.amazonaws.com/my-app/x.dump", false},
		{"https://example.com/a/x.zip", "https://EXAMPLE.com/token/x.zip", true},
		{"https://example.com/a/x.zip", "https://example.org/a/x.zip", false},
	} {
		old, err := parseLink(tt.old)
		link, err2 := parseLink(tt.new)
		if err != nil || err2 != nil {
			t.Fatal(err, err2)
		}
		if got := link.mayReplace(old) == nil; got != tt.want {
			t.Errorf("%s for %s: %v, want %v", tt.new, tt.old, got, tt.want)
		}
	}
}

func TestProgressWithoutASiteIsNotUsed(t *testing.T) {
	t.Parallel()
	l, err := parseLink("https://b.s3.amazonaws.com/my-app/x.dump")
	if err != nil {
		t.Fatal(err)
	}
	j := &job{link: &linkSource{link: l}, screen: &screen{out: &safeBuffer{}}, dest: filepath.Join(t.TempDir(), "x.dump")}
	part, err := os.Create(j.partPath())
	if err != nil {
		t.Fatal(err)
	}
	defer part.Close()
	part.Truncate(100)
	remote := remoteFile{Size: 100, ETag: `"a-2"`, ranges: true}
	for site, want := range map[string]bool{"": false, "https://example.com": false, "s3:b": true} {
		state := fmt.Sprintf(`{"size":100,"etag":"\"a-2\"","site":%q,"key":"my-app/x.dump","todo":[[50,100]]}`, site)
		os.WriteFile(j.statePath(), []byte(state), 0o600)
		if got := j.loadPieces(remote, part) != nil; got != want {
			t.Errorf("site %q: resumed %v, want %v", site, got, want)
		}
	}
}

// A partial file from one site must not end up inside a download from another.
func TestResumeOnlyFromTheSameSite(t *testing.T) {
	t.Parallel()
	etag := func(_ int, w http.ResponseWriter, _ *http.Request) bool { w.Header().Set("ETag", `"a"`); return false }
	bad := newWebServer(t, 4<<20)
	clear(bad.data)
	bad.rate, bad.first = 1<<20, etag
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	j, _ := testJob(t, bad.link(), dir)
	if err := j.run(ctx); err == nil {
		t.Fatal("expected it to stop")
	}
	if _, err := os.Stat(j.statePath()); err != nil {
		t.Fatal(err)
	}
	good := newWebServer(t, 4<<20)
	good.first = etag
	j, _ = testJob(t, good.link(), dir)
	if err := j.run(testContext(t)); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, j, good.data)
}

func TestServerThatSendsMoreThanItSaid(t *testing.T) {
	t.Parallel()
	s := newWebServer(t, 1<<20)
	s.first = func(n int, w http.ResponseWriter, _ *http.Request) bool {
		if n == 0 {
			w.Header().Set("Content-Length", "1000")
			w.Write(make([]byte, 1000))
			return true
		}
		for range 64 { // no Content-Length this time, and far more data
			w.Write(make([]byte, 32<<10))
			w.(http.Flusher).Flush()
		}
		return true
	}
	j, _ := testJob(t, s.link(), t.TempDir())
	if err := j.run(testContext(t)); !errors.Is(err, errChanged) {
		t.Errorf("got %v", err)
	}
}

func TestForceDoesNotCoverANameTheServerChose(t *testing.T) {
	s := newWebServer(t, 1000)
	s.first = func(_ int, w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Content-Disposition", `attachment; filename="notes.txt"`)
		return false
	}
	dir := t.TempDir()
	notes := filepath.Join(dir, "notes.txt")
	os.WriteFile(notes, []byte("mine"), 0o600)
	if code, _ := runCLI(t, s.link(), "--force", "-o", dir); code == 0 {
		t.Error("it did not refuse")
	}
	if got, _ := os.ReadFile(notes); string(got) != "mine" {
		t.Error("the server replaced a file of its choice")
	}
	if code, log := runCLI(t, s.link(), "--force", "-o", notes); code != 0 {
		t.Errorf("refused the name the person gave\n%s", log)
	}
}

// A connection that hangs says nothing about how many the server allows.
func TestStalledConnectionsDoNotLowerTheLimit(t *testing.T) {
	t.Parallel()
	s := newFakeS3(t, 8<<20)
	s.rate = func(conn int) int {
		if conn >= 1 && conn <= 4 {
			return 128 << 10 // alone, each 1 MB piece would take 8 seconds
		}
		return 4 << 20
	}
	s.fault = func(conn, _ int) string {
		if conn >= 5 && conn <= 8 {
			return "stall"
		}
		return ""
	}
	j, _ := testJob(t, s.newLink(time.Minute), t.TempDir())
	j.opt.stall = time.Second
	began := time.Now()
	if err := j.run(testContext(t)); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, j, s.data)
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("took %v, so idle connections did not help", took)
	}
}
