package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"
)

//go:embed page
var pageFiles embed.FS

// page is edl in the browser: a form with every option, and one download at a
// time. It is served to this computer only.
type page struct {
	ctx   context.Context // ends when edl quits
	host  string          // the only address the page is served at
	token string          // the browser sends it with every request to /api/
	first request         // from the command line, to fill the form
	files http.Handler
	show  func(path string) error // shows a file in the file manager

	mu      sync.Mutex
	current *pageDownload
	closed  bool // quitting, so nothing new may start
	running sync.WaitGroup
}

func newPage(ctx context.Context, host, token string, first request) *page {
	files, err := fs.Sub(pageFiles, "page")
	if err != nil {
		panic(err) // the folder is part of the program
	}
	return &page{ctx: ctx, host: host, token: token, first: first, files: http.FileServerFS(files), show: showInFolder}
}

// servePage runs the page until edl is told to quit.
func servePage(ctx context.Context, first request, out io.Writer) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "edl: could not start the page: %v\n", err)
		return 1
	}
	secret := make([]byte, 16)
	rand.Read(secret)
	p := newPage(ctx, ln.Addr().String(), hex.EncodeToString(secret), first)
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)

	// The token is after the #, which browsers keep to themselves.
	address := "http://" + p.host + "/#" + p.token
	fmt.Fprintf(out, "edl is open in your browser. If no page appeared, go to:\n  %s\nPress Ctrl+C here to quit.\n", address)
	if file, remove, err := signpost(address); err == nil {
		defer remove()
		_ = openBrowser(file) // the address is printed for when this fails
	}

	<-ctx.Done()
	wait, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if srv.Shutdown(wait) != nil {
		srv.Close()
	}
	p.mu.Lock()
	p.closed = true
	d := p.current
	p.mu.Unlock()
	p.running.Wait() // a download saves its progress before it stops
	if d != nil && d.cutShort() {
		fmt.Fprintln(os.Stderr, "edl: "+firstLetter(d.view().Problem, unicode.ToLower))
		return 130
	}
	return 0
}

// signpost writes a file that sends the browser on to the page. Everyone on
// this computer can see the arguments of a running command, so the browser is
// started with this file, which only its owner can read, and not with the
// address and its token.
func signpost(address string) (file string, remove func(), err error) {
	dir, err := os.MkdirTemp("", "edl-")
	if err != nil {
		return "", nil, err
	}
	file = filepath.Join(dir, "open.html")
	text := `<!doctype html><meta charset="utf-8"><title>edl</title>` +
		`<meta http-equiv="refresh" content="0;url=` + html.EscapeString(address) + `">`
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		os.RemoveAll(dir)
		return "", nil, err
	}
	return file, func() { os.RemoveAll(dir) }, nil
}

// openBrowser is a variable so that tests do not open one.
var openBrowser = func(file string) error {
	return launch(opener(), file)
}

func showInFolder(path string) error {
	if runtime.GOOS == "darwin" {
		return launch("open", "-R", path)
	}
	return launch(opener(), filepath.Dir(path))
}

func opener() string {
	if runtime.GOOS == "darwin" {
		return "open"
	}
	return "xdg-open"
}

func launch(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

func (p *page) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Any web site can make the browser send requests to this computer. The
	// Host check stops a site that points its own name at 127.0.0.1. The token
	// stops every other one, because a site cannot read it or send the header.
	if r.Host != p.host {
		http.Error(w, "edl only answers at http://"+p.host, http.StatusForbidden)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; "+
		"connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")

	if !strings.HasPrefix(r.URL.Path, "/api/") {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "not allowed", http.StatusMethodNotAllowed)
			return
		}
		p.files.ServeHTTP(w, r)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Edl-Token")), []byte(p.token)) != 1 {
		answer(w, http.StatusForbidden, errors.New("this page is not from the edl that is running now"))
		return
	}

	var body request
	if r.Method == http.MethodPost {
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			answer(w, http.StatusUnsupportedMediaType, errors.New("edl expects JSON"))
			return
		}
		// A signed link can be thousands of characters long.
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
			answer(w, http.StatusBadRequest, errors.New("edl could not read that"))
			return
		}
	}

	switch r.Method + " " + r.URL.Path {
	case "GET /api/setup":
		answer(w, http.StatusOK, map[string]any{"version": version, "folder": tilde(usualFolder()), "form": p.first})
	case "GET /api/state":
		var v *downloadView
		if d := p.download(); d != nil {
			view := d.view()
			v = &view
		}
		answer(w, http.StatusOK, map[string]any{"download": v})
	case "POST /api/download":
		status, err := p.start(body)
		answer(w, status, err)
	case "POST /api/link":
		d := p.download()
		switch {
		case strings.TrimSpace(body.Link) == "":
			answer(w, http.StatusBadRequest, errors.New("paste the new link first"))
		case d == nil || !d.offer(r.Context(), body.Link):
			answer(w, http.StatusConflict, errors.New("edl is not waiting for a link any more"))
		default:
			answer(w, http.StatusOK, nil)
		}
	case "POST /api/stop":
		if d := p.download(); d != nil {
			d.stop()
		}
		answer(w, http.StatusOK, nil)
	case "POST /api/show":
		d := p.download()
		if d == nil {
			answer(w, http.StatusConflict, errors.New("there is no file to show yet"))
			return
		}
		v := d.view()
		if _, err := os.Stat(v.Dest); v.State != "done" || err != nil {
			answer(w, http.StatusConflict, errors.New("the file is not there"))
		} else if err := p.show(v.Dest); err != nil {
			answer(w, http.StatusInternalServerError, errors.New("could not open the folder"))
		} else {
			answer(w, http.StatusOK, nil)
		}
	default:
		answer(w, http.StatusNotFound, errors.New("edl does not know that request"))
	}
}

// answer sends JSON: an error in words, nothing, or the value itself.
func answer(w http.ResponseWriter, status int, v any) {
	switch e := v.(type) {
	case error:
		v = map[string]string{"error": firstLetter(e.Error(), unicode.ToUpper)}
	case nil:
		v = struct{}{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (p *page) download() *pageDownload {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.current
}

// start begins a download. The error is nil when it has begun.
func (p *page) start(r request) (int, error) {
	if err := r.check(); err != nil {
		return http.StatusBadRequest, err
	}
	r.Output = withHome(strings.TrimSpace(r.Output))

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.ctx.Err() != nil {
		return http.StatusServiceUnavailable, errors.New("edl is quitting")
	}
	if p.current != nil && p.current.view().State == "running" {
		return http.StatusConflict, errors.New("a download is already running")
	}
	ctx, cancel := context.WithCancel(p.ctx)
	d := &pageDownload{state: "running", size: -1, links: make(chan string), stop: cancel}
	j, err := r.job(d, d)
	if err != nil {
		cancel()
		return http.StatusBadRequest, err
	}
	p.current = d
	p.running.Add(1)
	go func() {
		defer p.running.Done()
		defer cancel()
		err := j.run(ctx)
		d.finish(j, err, ctx.Err() != nil, p.ctx.Err() != nil)
	}()
	return http.StatusOK, nil
}

// pageDownload is one download as the page shows it. The download reports to
// it, and asks it for a new link when the old one stops working.
type pageDownload struct {
	stop  context.CancelFunc
	links chan string // new links from the page

	mu       sync.Mutex
	state    string // running, done, failed or stopped
	dest     string
	size     int64 // -1 while the server has not said
	received int64
	speed    float64
	open     int
	todo     [][2]int64
	messages []string
	problem  string
	asking   bool // waiting for a new link
	quitting bool // stopped because edl quit, not because the person asked
}

// downloadView is what the page gets to see. The link is not part of it.
type downloadView struct {
	State       string     `json:"state"`
	Dest        string     `json:"dest"`
	Size        int64      `json:"size"`
	Received    int64      `json:"received"`
	Speed       float64    `json:"speed"`
	Connections int        `json:"connections"`
	Todo        [][2]int64 `json:"todo"` // the parts of the file that are still missing
	Messages    []string   `json:"messages"`
	Problem     string     `json:"problem"`
	NeedsLink   bool       `json:"needsLink"`
}

func (d *pageDownload) view() downloadView {
	d.mu.Lock()
	defer d.mu.Unlock()
	return downloadView{State: d.state, Dest: d.dest, Size: d.size, Received: d.received, Speed: d.speed,
		Connections: d.open, Todo: d.todo, Messages: append([]string{}, d.messages...), Problem: d.problem, NeedsLink: d.asking}
}

func (d *pageDownload) say(format string, args ...any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.messages = append(d.messages, fmt.Sprintf(format, args...))
	if extra := len(d.messages) - 200; extra > 0 {
		d.messages = d.messages[extra:]
	}
}

func (d *pageDownload) file(dest string, size int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dest, d.size = dest, size
}

func (d *pageDownload) progress(size, left int64, speed float64, open int, todo [][2]int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.size, d.received, d.todo = size, size-left, todo
	if size < 0 { // not known, and left counts down from zero
		d.received, d.todo = -left, nil
	}
	d.speed, d.open = speed, open
}

func (d *pageDownload) finish(j *job, err error, stopped, quitting bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.speed, d.open, d.asking, d.quitting = 0, 0, false, stopped && quitting
	if j.dest != "" {
		d.dest = j.dest
	}
	switch {
	case err == nil:
		d.state, d.todo = "done", nil
		if info, err := os.Stat(d.dest); err == nil {
			d.size, d.received = info.Size(), info.Size()
		}
	case stopped:
		d.state, d.problem = "stopped", firstLetter(j.failure(err, true, "download again"), unicode.ToUpper)
	default:
		d.state, d.problem = "failed", firstLetter(j.failure(err, false, "download again"), unicode.ToUpper)
	}
}

// cutShort reports whether quitting edl stopped this download.
func (d *pageDownload) cutShort() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.quitting
}

// renew waits for the person to paste a new link into the page.
func (d *pageDownload) renew(ctx context.Context) (string, error) {
	d.ask(true)
	defer d.ask(false)
	select {
	case link := <-d.links:
		return link, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (d *pageDownload) ask(asking bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asking = asking
}

// offer hands over a new link, and reports whether the download took it.
func (d *pageDownload) offer(ctx context.Context, link string) bool {
	d.mu.Lock()
	asking := d.asking
	d.mu.Unlock()
	if !asking {
		return false
	}
	select {
	case d.links <- link:
		return true
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
	}
	return false
}

// withHome does what the shell does for a path on the command line.
func withHome(path string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return home + path[1:] // as typed: a / at the end means a folder
	}
	return path
}

// tilde shortens a folder for showing, the other way around.
func tilde(path string) string {
	path, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if home, err := os.UserHomeDir(); err == nil {
		if rest, ok := strings.CutPrefix(path, home+"/"); ok {
			return "~/" + rest
		}
	}
	return path
}

func firstLetter(s string, change func(rune) rune) string {
	for i, r := range s {
		return string(change(r)) + s[i+len(string(r)):]
	}
	return s
}
