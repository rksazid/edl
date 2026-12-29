// Command edl, the easy downloader, fetches a file quickly over many
// connections. It keeps going when a connection drops or a short-lived download
// link expires.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
)

var version = "dev" // set by the release build

const usage = `edl, the easy downloader: gets files from any http or https link, fast.

Usage:
  edl                  asks for the link, so you do not need quotes
  edl "<link>"         put the link in quotes: it contains & characters
  edl --ui             opens edl in your browser, with every option below

Options:
  -o, --output PATH    file or folder to save to (default: ~/Downloads)
  -c, --connections N  parallel connections, 1 to 64 (default: 16, and up to 32
                       while that makes the download faster)
      --sha256 HEX     check the file against this SHA-256 checksum
      --force          replace a file that already exists
      --version        show the version

For Heroku database backups on S3:
      --app NAME       app to ask for a new link (default: read from the link)
      --no-heroku      never use the Heroku CLI

When a link expires, edl asks you to paste a new one. For Heroku backups it gets
one through your Heroku login. If a download is interrupted, run edl again with
a link to the same file and it continues where it stopped.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdin, os.Stdout))
}

// request is one download, as asked for on the command line or in the page.
type request struct {
	Link        string `json:"link"`
	Output      string `json:"output"`      // file or folder, empty for the usual place
	Connections int    `json:"connections"` // exactly this many, or 0 to let edl choose
	SHA256      string `json:"sha256"`
	Force       bool   `json:"force"`
	App         string `json:"app"`
	NoHeroku    bool   `json:"noHeroku"`
}

// check looks at everything except the link.
func (r *request) check() error {
	if r.Connections < 0 || r.Connections > 64 {
		return errors.New("--connections must be between 1 and 64")
	}
	r.SHA256 = strings.ToLower(strings.TrimSpace(r.SHA256))
	if r.SHA256 != "" && !sha256Hex.MatchString(r.SHA256) {
		return errors.New("--sha256 needs 64 characters, 0-9 and a-f")
	}
	if r.App != "" && !appName.MatchString(r.App) {
		return fmt.Errorf("%q is not a Heroku app name", r.App)
	}
	return nil
}

// job makes the download for a request. person is asked for a new link when
// nothing else can get one, and may be nil.
func (r request) job(scr display, person renewer) (*job, error) {
	link, err := parseLink(r.Link)
	if err != nil {
		return nil, err
	}
	opt := defaultOptions()
	if r.Connections > 0 {
		opt.connections, opt.maxConnections = r.Connections, r.Connections // exactly what was asked for
	}
	src := &linkSource{link: link, say: scr.say}
	app := r.App
	if app == "" {
		app = link.herokuApp()
	}
	if !r.NoHeroku && (app != "" || link.onS3 && strings.HasSuffix(link.key, ".dump")) {
		src.renewers = append(src.renewers, herokuRenewer{app: app, key: link.key, say: scr.say})
	}
	if person != nil {
		src.renewers = append(src.renewers, person)
	}
	return &job{opt: opt, link: src, screen: scr, output: r.Output, sha256: r.SHA256, force: r.Force}, nil
}

func run(ctx context.Context, args []string, in *os.File, out *os.File) int {
	var r request
	connections := defaultOptions().connections
	var showVersion, inBrowser bool
	flags := flag.NewFlagSet("edl", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&r.Output, "o", "", "")
	flags.StringVar(&r.Output, "output", "", "")
	flags.IntVar(&connections, "c", connections, "")
	flags.IntVar(&connections, "connections", connections, "")
	flags.StringVar(&r.SHA256, "sha256", "", "")
	flags.StringVar(&r.App, "app", "", "")
	flags.BoolVar(&r.NoHeroku, "no-heroku", false, "")
	flags.BoolVar(&r.Force, "force", false, "")
	flags.BoolVar(&inBrowser, "ui", false, "")
	flags.BoolVar(&showVersion, "version", false, "")

	fail := func(format string, a ...any) int {
		fmt.Fprintf(os.Stderr, "edl: "+format+"\n", a...)
		return 1
	}

	// The flag package stops at the first plain argument; allow any order.
	var links []string
	for rest := args; ; {
		if err := flags.Parse(rest); errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(out, usage)
			return 0
		} else if err != nil {
			return fail("%v (see edl --help)", err)
		}
		if flags.NArg() == 0 {
			break
		}
		links, rest = append(links, flags.Arg(0)), flags.Args()[1:]
	}
	if showVersion {
		fmt.Fprintf(out, "edl %s %s/%s\n", version, runtime.GOOS, runtime.GOARCH)
		return 0
	}
	if len(links) > 1 {
		return fail("one link at a time, please (see edl --help)")
	}
	if connections < 1 {
		return fail("--connections must be between 1 and 64")
	}
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "c" || f.Name == "connections" {
			r.Connections = connections
		}
	})
	if err := r.check(); err != nil {
		return fail("%v", err)
	}
	if len(links) == 1 {
		r.Link = links[0]
	}
	// Without the page, the window would close before anybody can read it.
	if inBrowser || len(args) == 0 && doubleClicked() {
		return servePage(ctx, r, out)
	}

	scr := &screen{out: out, fancy: isTerminal(out) && canRedraw(out)}
	lines := &lineReader{src: in}
	if r.Link == "" {
		done := scr.ask("Paste the download link: ")
		line, err := lines.next(ctx)
		done()
		if err != nil || strings.TrimSpace(line) == "" {
			fmt.Fprintln(out)
			return fail("no link given (see edl --help)")
		}
		r.Link = line
	}
	var person renewer
	if isTerminal(in) {
		person = promptRenewer{lines: lines, ask: scr.ask}
	}
	j, err := r.job(scr, person)
	if err != nil {
		return fail("%v", err)
	}
	err = j.run(ctx)
	if err == nil {
		return 0
	}
	scr.mu.Lock()
	scr.clear()
	scr.mu.Unlock()
	if ctx.Err() != nil {
		fmt.Fprintln(os.Stderr, "edl: "+j.failure(err, true, "run edl again"))
		return 130
	}
	return fail("%s", j.failure(err, false, "run edl again"))
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// usualFolder is where files go when nobody says where.
func usualFolder() string {
	if home, err := os.UserHomeDir(); err == nil {
		if info, err := os.Stat(filepath.Join(home, "Downloads")); err == nil && info.IsDir() {
			return filepath.Join(home, "Downloads")
		}
	}
	return "."
}

func destination(output, name string) (string, error) {
	if output == "" {
		output = usualFolder()
	}
	info, err := os.Stat(output)
	if (err == nil && info.IsDir()) || os.IsPathSeparator(output[len(output)-1]) {
		output = filepath.Join(output, name)
	}
	if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
		return "", err
	}
	return filepath.Abs(output)
}
