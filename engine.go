package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type options struct {
	connections int
	minPiece    int64         // never split a piece into parts smaller than this
	stall       time.Duration // give up on a connection that sends nothing for this long
	worthALink  time.Duration // only fetch a new link for speed if this much time is left
	maxFailures int           // failures in a row, on one piece, before stopping
	backoff     time.Duration // first wait after a failure; doubles each time
}

func defaultOptions() options {
	return options{
		connections: 16,
		minPiece:    2 << 20,
		stall:       20 * time.Second,
		worthALink:  90 * time.Second, // a new link takes 20-40 seconds to arrive
		maxFailures: 10,
		backoff:     500 * time.Millisecond,
	}
}

// remoteFile is what the server says about the file.
type remoteFile struct {
	Size       int64  `json:"size"`
	ETag       string `json:"etag"`
	encryption string
	ranges     bool // the server can send parts of the file
}

var (
	errRefused = errors.New("the server refused the link")
	errChanged = errors.New("the file changed on the server while downloading")
)

// piece is a part of the file that still has to be fetched: [pos, end).
type piece struct {
	pos, end  int64
	active    bool
	failures  int
	notBefore time.Time

	began    time.Time // when the current connection started receiving
	beganPos int64

	from    *piece // set while this is only a plan to split another piece
	claimed bool   // another connection is planning to split this piece
}

func (p *piece) left() int64 { return p.end - p.pos }

// rate is the speed of the current connection, in bytes per second.
func (p *piece) rate() float64 {
	secs := time.Since(p.began).Seconds()
	if p.began.IsZero() || secs < 0.5 {
		return 0
	}
	return float64(p.pos-p.beganPos) / secs
}

type engine struct {
	opt    options
	client *http.Client
	link   *linkSource
	say    func(string, ...any)

	mu        sync.Mutex
	wake      *sync.Cond
	remote    remoteFile
	pieces    []*piece
	speed     float64 // smoothed total, bytes per second
	fatal     error   // stops everything
	linkGone  error   // no usable link: finish open connections, start no others
	noSpeedup bool    // a new link for speed alone was not available
	nextSplit time.Time
}

func newEngine(opt options, link *linkSource, say func(string, ...any)) *engine {
	e := &engine{opt: opt, link: link, say: say}
	e.wake = sync.NewCond(&e.mu)
	e.client = &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConnsPerHost:   opt.connections,
		DisableCompression:    true, // the bytes on disk must be the bytes on S3
		ReadBufferSize:        256 << 10,
	}}
	return e
}

// get asks for the bytes [from, to), or for the whole file when to is 0.
func (e *engine) get(ctx context.Context, from, to int64) (*http.Response, int, error) {
	raw, gen := e.link.current()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, gen, err
	}
	req.Header.Set("User-Agent", "bdl/"+version)
	if to > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to-1))
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, gen, withoutLink(err)
	}
	switch {
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent:
		e.link.accepted(gen)
		return resp, gen, nil
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized:
		resp.Body.Close()
		return nil, gen, errRefused
	}
	resp.Body.Close()
	return nil, gen, statusError(resp.StatusCode)
}

type statusError int

func (s statusError) Error() string {
	return fmt.Sprintf("the server answered %d %s", int(s), http.StatusText(int(s)))
}

// permanent is true when trying again cannot help.
func (s statusError) permanent() bool {
	return s >= 400 && s < 500 && s != http.StatusRequestTimeout && s != http.StatusTooManyRequests
}

// probe asks for one byte to learn the size of the file. A HEAD request would
// be refused, because the link is signed for GET only.
func (e *engine) probe(ctx context.Context) (remoteFile, error) {
	for failures := 0; ; {
		resp, gen, err := e.get(ctx, 0, 1)
		var status statusError
		switch {
		case err == nil:
			resp.Body.Close()
			if t, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
				e.link.serverTime(t)
			}
			f := remoteFile{
				ETag:       resp.Header.Get("ETag"),
				encryption: resp.Header.Get("X-Amz-Server-Side-Encryption"),
				Size:       resp.ContentLength,
			}
			if resp.StatusCode == http.StatusPartialContent {
				if _, f.Size, err = contentRange(resp); err != nil {
					return f, err
				}
				f.ranges = true
			}
			return f, nil
		case ctx.Err() != nil:
			return remoteFile{}, ctx.Err()
		case errors.Is(err, errRefused):
			if err := e.link.replace(ctx, gen); err != nil {
				return remoteFile{}, err
			}
			continue
		case errors.As(err, &status) && status == http.StatusRequestedRangeNotSatisfiable:
			return remoteFile{}, errors.New("the file on the server is empty")
		case errors.As(err, &status) && status.permanent():
			return remoteFile{}, err
		}
		if failures++; failures > e.opt.maxFailures {
			return remoteFile{}, err
		}
		if failures == 1 {
			e.say("Could not connect (%v). Trying again...", err)
		}
		select {
		case <-time.After(e.pause(failures)):
		case <-ctx.Done():
			return remoteFile{}, ctx.Err()
		}
	}
}

func (e *engine) pause(failures int) time.Duration {
	return min(e.opt.backoff<<min(failures-1, 10), 30*time.Second)
}

func contentRange(resp *http.Response) (start, total int64, err error) {
	h := resp.Header.Get("Content-Range") // "bytes 0-99/1234"
	span, size, ok := strings.Cut(strings.TrimPrefix(h, "bytes "), "/")
	first, _, ok2 := strings.Cut(span, "-")
	start, err1 := strconv.ParseInt(first, 10, 64)
	total, err2 := strconv.ParseInt(size, 10, 64)
	if !ok || !ok2 || err1 != nil || err2 != nil {
		return 0, 0, fmt.Errorf("the server sent an unusable Content-Range (%q)", h)
	}
	return start, total, nil
}

// evenPieces cuts the file into one piece per connection. Large pieces matter:
// a connection that is already open keeps going after the link expires.
func evenPieces(size int64, opt options) []*piece {
	n := max(1, min(int64(opt.connections), size/opt.minPiece))
	var ps []*piece
	for i := range n {
		ps = append(ps, &piece{pos: size * i / n, end: size * (i + 1) / n})
	}
	return ps
}

// run downloads e.pieces into out. It returns nil only when all of them are
// complete.
func (e *engine) run(ctx context.Context, out *os.File) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	go func() {
		last, lastLeft := time.Now(), e.left()
		for {
			select {
			case <-ctx.Done():
				// Under the lock, or a worker about to wait would miss it.
				e.mu.Lock()
				e.wake.Broadcast()
				e.mu.Unlock()
				return
			case <-tick.C:
			}
			left := e.left()
			secs := time.Since(last).Seconds()
			e.mu.Lock()
			now := float64(lastLeft-left) / secs
			if e.speed == 0 {
				e.speed = now
			}
			e.speed += (now - e.speed) * 0.2
			e.mu.Unlock()
			last, lastLeft = time.Now(), left
			e.wake.Broadcast() // idle connections look for work again
		}
	}()

	var wg sync.WaitGroup
	for range e.opt.connections {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.worker(ctx, cancel, out)
		}()
	}
	wg.Wait()

	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.fatal != nil:
		return e.fatal
	case e.leftLocked() == 0:
		return nil
	case e.linkGone != nil:
		return e.linkGone
	}
	return ctx.Err()
}

func (e *engine) worker(ctx context.Context, stop func(), out *os.File) {
	for {
		p, renewGen := e.next(ctx)
		if p == nil && renewGen < 0 {
			return
		}
		if p == nil { // a new link would let this idle connection help
			if err := e.link.replace(ctx, renewGen); err != nil {
				e.mu.Lock()
				e.noSpeedup = true
				e.mu.Unlock()
			}
			continue
		}

		gen, err := e.fetch(ctx, p, out)

		e.mu.Lock()
		p.active, p.began = false, time.Time{}
		if errors.Is(err, errRefused) {
			e.link.refused(gen)
		}
		// A split that did not happen costs nothing: the first connection
		// still has the whole piece.
		planned := p.from != nil
		if planned {
			p.from.claimed = false
		}
		var status statusError
		switch {
		case err == nil || ctx.Err() != nil || errors.Is(err, errRefused):
		case errors.Is(err, errChanged), errors.As(err, &status) && status.permanent(), isDiskError(err):
			e.fatal = err
			stop()
		case planned:
			e.nextSplit = time.Now().Add(time.Second)
		default:
			p.failures++
			p.notBefore = time.Now().Add(e.pause(p.failures))
			if p.failures > e.opt.maxFailures {
				e.fatal = fmt.Errorf("the connection keeps failing: %w", err)
				stop()
			}
		}
		e.mu.Unlock()
		e.wake.Broadcast()

		if errors.Is(err, errRefused) && !planned && ctx.Err() == nil {
			if err := e.link.replace(ctx, gen); err != nil && ctx.Err() == nil {
				e.mu.Lock()
				e.linkGone = err
				e.mu.Unlock()
				e.wake.Broadcast()
			}
		}
	}
}

// next waits for something to do. It returns a piece to fetch, or a link
// generation (0 or more) that is worth replacing, or neither when there is
// nothing left for this connection.
func (e *engine) next(ctx context.Context) (*piece, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for {
		if ctx.Err() != nil || e.fatal != nil || e.linkGone != nil || e.leftLocked() == 0 {
			return nil, -1
		}
		for _, p := range e.pieces {
			if !p.active && p.left() > 0 && time.Now().After(p.notBefore) {
				p.active = true
				return p, -1
			}
		}
		if slowest := e.slowest(); slowest != nil && time.Now().After(e.nextSplit) {
			if !e.link.expired() {
				return e.split(slowest), -1
			}
			if !e.noSpeedup && e.speed > 0 && e.leftLocked() > int64(e.speed*e.opt.worthALink.Seconds()) {
				_, gen := e.link.current()
				return nil, gen
			}
		}
		e.wake.Wait()
	}
}

// slowest finds the open connection that would finish last.
func (e *engine) slowest() *piece {
	var found *piece
	var longest float64
	for _, p := range e.pieces {
		if !p.active || p.claimed || p.left() < 2*e.opt.minPiece {
			continue
		}
		wait := float64(p.left()) / max(p.rate(), 1)
		if found == nil || wait > longest {
			found, longest = p, wait
		}
	}
	return found
}

// split plans to take the end of a piece away from its connection, sized so
// that both connections should finish together. The piece itself only shrinks
// in accept, once the server has agreed to send the taken part: if the link has
// just expired, the first connection must keep going to the end.
func (e *engine) split(p *piece) *piece {
	share := 0.5
	if mine, usual := p.rate(), e.speed/float64(e.opt.connections); mine > 0 && usual > 0 {
		share = mine / (mine + usual)
	}
	keep := int64(float64(p.left()) * share)
	keep = max(e.opt.minPiece, min(keep, p.left()-e.opt.minPiece))
	p.claimed = true
	return &piece{pos: p.pos + keep, end: p.end, active: true, from: p}
}

// accept completes a planned split. It returns false when the first connection
// got there before the new one, so there is nothing left to take.
func (e *engine) accept(p *piece) bool {
	first := p.from
	first.claimed, p.from = false, nil
	if first.pos >= p.pos {
		return false
	}
	first.end = p.pos
	e.pieces = append(e.pieces, p)
	return true
}

func (e *engine) fetch(ctx context.Context, p *piece, out *os.File) (gen int, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	e.mu.Lock()
	from, to := p.pos, p.end
	e.mu.Unlock()

	resp, gen, err := e.get(ctx, from, to)
	if err != nil {
		return gen, err
	}
	defer resp.Body.Close()
	start, total, err := contentRange(resp)
	if err != nil {
		return gen, err
	}
	if start != from || total != e.remote.Size || resp.Header.Get("ETag") != e.remote.ETag {
		return gen, errChanged
	}

	e.mu.Lock()
	p.began, p.beganPos = time.Now(), from
	useful := p.from == nil || e.accept(p)
	e.mu.Unlock()
	if !useful {
		return gen, nil
	}

	watchdog := time.AfterFunc(e.opt.stall, cancel)
	defer watchdog.Stop()
	buf := make([]byte, 256<<10)
	pos := from
	for {
		n, readErr := resp.Body.Read(buf)
		watchdog.Reset(e.opt.stall)

		e.mu.Lock()
		end := p.end // another connection may have taken the tail
		e.mu.Unlock()
		if n = int(min(int64(n), end-pos)); n > 0 {
			if _, err := out.WriteAt(buf[:n], pos); err != nil {
				return gen, diskError{err}
			}
			pos += int64(n)
			e.mu.Lock()
			p.pos, p.failures = min(pos, p.end), 0
			e.mu.Unlock()
		}
		if pos >= end {
			return gen, nil
		}
		if readErr != nil {
			if readErr == io.EOF {
				readErr = io.ErrUnexpectedEOF
			}
			return gen, withoutLink(readErr)
		}
	}
}

type diskError struct{ error }

func (d diskError) Unwrap() error { return d.error }

func isDiskError(err error) bool {
	var d diskError
	return errors.As(err, &d)
}

func (e *engine) left() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.leftLocked()
}

func (e *engine) leftLocked() int64 {
	var n int64
	for _, p := range e.pieces {
		n += p.left()
	}
	return n
}

// status is a snapshot for the progress line and the resume file.
func (e *engine) status() (left int64, speed float64, open int, todo [][2]int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, p := range e.pieces {
		if p.left() > 0 {
			left += p.left()
			todo = append(todo, [2]int64{p.pos, p.end})
		}
		if p.active {
			open++
		}
	}
	return left, max(e.speed, 0), open, todo
}
