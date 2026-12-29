package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// testPage is the page with a browser that sends what the script would send.
type testPage struct {
	*page
	t     *testing.T
	url   string
	shown chan string
}

func newTestPage(t *testing.T, first request) *testPage {
	t.Helper()
	ctx, cancel := context.WithCancel(testContext(t))
	p := &testPage{page: newPage(ctx, "", "secret", first), t: t, shown: make(chan string, 1)}
	p.show = func(path string) error { p.shown <- path; return nil }
	srv := httptest.NewServer(p.page)
	p.host, p.url = srv.Listener.Addr().String(), srv.URL
	t.Cleanup(func() { cancel(); p.running.Wait(); srv.Close() })
	return p
}

func (p *testPage) send(method, path string, body any, change func(*http.Request)) (int, string) {
	p.t.Helper()
	var data io.Reader
	if body != nil {
		encoded, _ := json.Marshal(body)
		data = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, p.url+path, data)
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("X-Edl-Token", p.token)
	req.Header.Set("Content-Type", "application/json")
	if change != nil {
		change(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(text)
}

func (p *testPage) start(r request) {
	p.t.Helper()
	if status, text := p.send("POST", "/api/download", r, nil); status != http.StatusOK {
		p.t.Fatalf("download did not start: %d %s", status, text)
	}
}

// waitFor looks at the download the way the page does, until it is as wanted.
func (p *testPage) waitFor(what string, ok func(downloadView) bool) downloadView {
	p.t.Helper()
	var text string
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		var state struct{ Download *downloadView }
		_, text = p.send("GET", "/api/state", nil, nil)
		if err := json.Unmarshal([]byte(text), &state); err != nil {
			p.t.Fatalf("%v in %s", err, text)
		}
		if state.Download != nil && ok(*state.Download) {
			return *state.Download
		}
	}
	p.t.Fatalf("the download never was %s: %s", what, text)
	return downloadView{}
}

// peak is the most connections the server had open at once.
func peak(s *webServer) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peak
}

func is(state string) func(downloadView) bool {
	return func(v downloadView) bool { return v.State == state }
}

func TestPageDownloads(t *testing.T) {
	s := newWebServer(t, 3<<20)
	dir := t.TempDir()
	p := newTestPage(t, request{})
	if status, text := p.send("POST", "/api/show", struct{}{}, nil); status == http.StatusOK {
		t.Errorf("showed a file before there was one: %s", text)
	}
	p.start(request{Link: s.link() + "?signature=hidden", Output: dir + "/", Connections: 4})
	v := p.waitFor("done", is("done"))

	want := filepath.Join(dir, "backup.bin")
	if got, _ := os.ReadFile(want); !bytes.Equal(got, s.data) {
		t.Error("downloaded bytes differ from the original")
	}
	if v.Dest != want || v.Size != 3<<20 || v.Received != v.Size || len(v.Todo) != 0 {
		t.Errorf("the page was told %+v", v)
	}
	if text := strings.Join(v.Messages, "\n"); !strings.Contains(text, "Saved to "+want) {
		t.Errorf("messages:\n%s", text)
	}
	if peak(s) > 4 {
		t.Errorf("%d connections, but 4 were asked for", peak(s))
	}
	if status, text := p.send("POST", "/api/show", struct{}{}, nil); status != http.StatusOK || <-p.shown != want {
		t.Errorf("did not show the file: %d %s", status, text)
	}
	// A signed link gives access to the file, so the page never gets it back.
	for _, path := range []string{"/api/state", "/api/setup"} {
		if _, text := p.send("GET", path, nil, nil); strings.Contains(text, "hidden") {
			t.Errorf("%s gives the link away: %s", path, text)
		}
	}
}

func TestPageKeepsOtherSitesOut(t *testing.T) {
	p := newTestPage(t, request{})
	link := request{Link: "https://example.com/file.bin", Output: t.TempDir()}
	for name, change := range map[string]func(*http.Request){
		"no token":       func(r *http.Request) { r.Header.Del("X-Edl-Token") },
		"wrong token":    func(r *http.Request) { r.Header.Set("X-Edl-Token", "guess") },
		"another name":   func(r *http.Request) { r.Host = "evil.example:80" },
		"localhost name": func(r *http.Request) { r.Host = strings.Replace(p.host, "127.0.0.1", "localhost", 1) },
	} {
		if status, text := p.send("POST", "/api/download", link, change); status != http.StatusForbidden {
			t.Errorf("%s: got %d %s", name, status, text)
		}
		if status, text := p.send("GET", "/api/state", nil, change); status != http.StatusForbidden {
			t.Errorf("%s: got %d %s", name, status, text)
		}
	}
	// A form on another site can post, but not as JSON.
	asForm := func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }
	if status, _ := p.send("POST", "/api/download", link, asForm); status != http.StatusUnsupportedMediaType {
		t.Errorf("a plain post got %d", status)
	}
	if p.download() != nil {
		t.Error("a download started")
	}
	if status, _ := p.send("POST", "/", link, nil); status != http.StatusMethodNotAllowed {
		t.Errorf("a post to the page got %d", status)
	}
}

func TestPageFiles(t *testing.T) {
	p := newTestPage(t, request{})
	for path, want := range map[string]string{"/": "<title>edl</title>", "/app.js": "X-Edl-Token", "/app.css": ".map", "/icon.svg": "<svg"} {
		resp, err := http.Get(p.url + path)
		if err != nil {
			t.Fatal(err)
		}
		text, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(text), want) {
			t.Errorf("%s: %d without %q", path, resp.StatusCode, want)
		}
		if policy := resp.Header.Get("Content-Security-Policy"); !strings.Contains(policy, "default-src 'none'") {
			t.Errorf("%s: policy %q", path, policy)
		}
	}
	// The script and the server must agree on the names in the form.
	script, _ := pageFiles.ReadFile("page/app.js")
	form, _ := json.Marshal(request{})
	var names map[string]any
	json.Unmarshal(form, &names)
	for name := range names {
		if !regexp.MustCompile(`\b` + name + `: `).Match(script) {
			t.Errorf("the script does not send %q", name)
		}
	}
}

func TestPageChecksTheForm(t *testing.T) {
	s := newWebServer(t, 4<<20)
	s.rate = 256 << 10
	dir := t.TempDir()
	p := newTestPage(t, request{})
	for _, bad := range []request{
		{Link: "nonsense"},
		{Link: ""},
		{Link: s.link(), Connections: 65},
		{Link: s.link(), Connections: -1},
		{Link: s.link(), SHA256: "abc"},
		{Link: s.link(), App: "x;y"},
	} {
		if status, text := p.send("POST", "/api/download", bad, nil); status != http.StatusBadRequest || !strings.Contains(text, `"error"`) {
			t.Errorf("%+v: got %d %s", bad, status, text)
		}
	}
	if status, _ := p.send("POST", "/api/link", request{Link: s.link()}, nil); status != http.StatusConflict {
		t.Errorf("took a new link without a download: %d", status)
	}

	p.start(request{Link: s.link(), Output: dir})
	if status, text := p.send("POST", "/api/download", request{Link: s.link(), Output: dir}, nil); status != http.StatusConflict {
		t.Errorf("a second download at once got %d %s", status, text)
	}
	if status, _ := p.send("POST", "/api/link", request{Link: s.link()}, nil); status != http.StatusConflict {
		t.Errorf("took a new link that nobody asked for: %d", status)
	}
}

func TestPageStopsAndContinues(t *testing.T) {
	s := newFakeS3(t, 8<<20)
	s.rate = func(int) int { return 512 << 10 }
	dir := t.TempDir()
	p := newTestPage(t, request{})
	p.start(request{Link: s.newLink(time.Minute), Output: dir, NoHeroku: true})
	v := p.waitFor("receiving", func(v downloadView) bool { return v.Received > 0 && len(v.Todo) > 1 })
	if v.Size != 8<<20 || v.Connections == 0 || filepath.Base(v.Dest) != "backup.bin" {
		t.Errorf("the page was told %+v", v)
	}
	for _, part := range v.Todo {
		if part[0] < 0 || part[0] >= part[1] || part[1] > v.Size {
			t.Errorf("missing part %v is not inside the file", part)
		}
	}

	p.send("POST", "/api/stop", struct{}{}, nil)
	v = p.waitFor("stopped", is("stopped"))
	if !strings.HasPrefix(v.Problem, "Stopped. Progress is saved: download again") {
		t.Errorf("problem: %q", v.Problem)
	}
	if _, err := os.Stat(v.Dest); err == nil {
		t.Fatal("an unfinished file must not have the final name")
	}

	s.mu.Lock()
	s.rate = nil
	s.mu.Unlock()
	p.start(request{Link: s.newLink(time.Minute), Output: dir, NoHeroku: true})
	v = p.waitFor("done", is("done"))
	if got, _ := os.ReadFile(v.Dest); !bytes.Equal(got, s.data) {
		t.Error("downloaded bytes differ from the original")
	}
	if text := strings.Join(v.Messages, "\n"); !strings.Contains(text, "Resuming") {
		t.Errorf("did not resume:\n%s", text)
	}
}

func TestPageAsksForANewLink(t *testing.T) {
	s := newFakeS3(t, 1<<20)
	dir := t.TempDir()
	p := newTestPage(t, request{})
	p.start(request{Link: s.newLink(-time.Second), Output: dir, NoHeroku: true})
	asking := func(v downloadView) bool { return v.NeedsLink }
	p.waitFor("asking for a link", asking)

	if status, text := p.send("POST", "/api/link", request{Link: "oops"}, nil); status != http.StatusOK {
		t.Fatalf("got %d %s", status, text)
	}
	v := p.waitFor("asking again", func(v downloadView) bool { return v.NeedsLink && len(v.Messages) > 0 })
	if !strings.Contains(v.Messages[len(v.Messages)-1], "not a download link") {
		t.Errorf("messages: %q", v.Messages)
	}
	if status, text := p.send("POST", "/api/link", request{Link: "  "}, nil); status != http.StatusBadRequest {
		t.Errorf("an empty link got %d %s", status, text)
	}

	p.send("POST", "/api/link", request{Link: s.newLink(time.Minute)}, nil)
	v = p.waitFor("done", is("done"))
	if got, _ := os.ReadFile(v.Dest); !bytes.Equal(got, s.data) || v.NeedsLink {
		t.Errorf("wrong contents, or still asking: %+v", v)
	}
}

func TestPageSaysWhyItFailed(t *testing.T) {
	s := newWebServer(t, 1<<20)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "backup.bin"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := newTestPage(t, request{})
	p.start(request{Link: s.link(), Output: dir})
	v := p.waitFor("failed", is("failed"))
	if !strings.Contains(v.Problem, "already exists") || !strings.HasPrefix(v.Problem, dir) {
		t.Errorf("problem: %q", v.Problem)
	}
	p.start(request{Link: s.link(), Output: dir, Force: true})
	p.waitFor("done", is("done"))
}

func TestHomeInThePath(t *testing.T) {
	home := filepath.Join(t.TempDir(), "me")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // Windows
	for typed, want := range map[string]string{
		"~": home, "~/": home + "/", "~/a/b.bin": home + "/a/b.bin", "~/new/": home + "/new/",
		"~other/x": "~other/x", "/tmp/~/x": "/tmp/~/x", "": "", "x": "x",
	} {
		if got := withHome(typed); got != want {
			t.Errorf("%q became %q, want %q", typed, got, want)
		}
	}
	if got := tilde(filepath.Join(home, "Downloads")); got != filepath.Join("~", "Downloads") {
		t.Errorf("got %q", got)
	}
	if other := filepath.Join(home+"l", "Downloads"); tilde(other) != other {
		t.Errorf("got %q", tilde(other))
	}
}

func TestUIOption(t *testing.T) {
	opened := make(chan string, 1)
	real := openBrowser
	openBrowser = func(file string) error { opened <- file; return nil }
	defer func() { openBrowser = real }()

	null, _ := os.Open(os.DevNull)
	defer null.Close()
	log := filepath.Join(t.TempDir(), "log")
	out, _ := os.Create(log)
	defer out.Close()
	ctx, quit := context.WithCancel(testContext(t))
	defer quit()
	exit := make(chan int, 1)
	go func() {
		exit <- run(ctx, []string{"--ui", "-c", "4", "https://example.com/a.bin?key=1", "--force"}, null, out)
	}()

	var file string
	select {
	case file = <-opened:
	case code := <-exit:
		t.Fatalf("edl --ui ended at once, with exit code %d", code)
	}
	// Others on this computer can see how the browser was started, so that is
	// with a file only the owner can read, and the address is inside it.
	text, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	address := regexp.MustCompile(`http://[^"]+`).FindString(string(text))
	if printed, _ := os.ReadFile(log); address == "" || !strings.Contains(string(printed), address) {
		t.Errorf("the address %q is not in what edl printed: %s", address, printed)
	}
	base, token, _ := strings.Cut(address, "/#")
	if strings.Contains(file, token) || !filepath.IsAbs(file) {
		t.Errorf("the browser was started with %q", file)
	}
	for _, path := range []string{file, filepath.Dir(file)} {
		if info, err := os.Stat(path); err != nil {
			t.Error(err)
		} else if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s can be read by others: %v", path, info.Mode())
		}
	}
	if !regexp.MustCompile(`^http://127\.0\.0\.1:\d+$`).MatchString(base) || len(token) != 32 {
		t.Fatalf("address %q", address)
	}
	req, _ := http.NewRequest("GET", base+"/api/setup", nil)
	req.Header.Set("X-Edl-Token", token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var setup struct{ Form request }
	if err := json.NewDecoder(resp.Body).Decode(&setup); err != nil {
		t.Fatal(err)
	}
	if want := (request{Link: "https://example.com/a.bin?key=1", Connections: 4, Force: true}); setup.Form != want {
		t.Errorf("the form starts with %+v", setup.Form)
	}

	// Quitting in the middle of a download keeps what has arrived.
	s := newWebServer(t, 4<<20)
	s.rate = 128 << 10
	dir := t.TempDir()
	body, _ := json.Marshal(request{Link: s.link(), Output: dir})
	req, _ = http.NewRequest("POST", base+"/api/download", bytes.NewReader(body))
	req.Header.Set("X-Edl-Token", token)
	req.Header.Set("Content-Type", "application/json")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("download did not start: %v %v", resp, err)
	}
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "backup.bin.part")); err == nil {
			break
		}
	}
	time.Sleep(300 * time.Millisecond)

	quit()
	if code := <-exit; code != 130 {
		t.Errorf("exit code %d, want 130 for a download that was cut short", code)
	}
	for _, name := range []string{"backup.bin.part", "backup.bin.part.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s was not kept", name)
		}
	}
	if _, err := http.Get(base + "/"); err == nil {
		t.Error("the page is still served after edl quit")
	}
	if _, err := os.Stat(filepath.Dir(file)); err == nil {
		t.Error("the file with the address was left behind")
	}
}
