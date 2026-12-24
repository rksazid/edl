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

func run(ctx context.Context, args []string, in *os.File, out *os.File) int {
	opt := defaultOptions()
	var output, app, checksum string
	var noHeroku, force, showVersion bool
	flags := flag.NewFlagSet("edl", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&output, "o", "", "")
	flags.StringVar(&output, "output", "", "")
	flags.IntVar(&opt.connections, "c", opt.connections, "")
	flags.IntVar(&opt.connections, "connections", opt.connections, "")
	flags.StringVar(&checksum, "sha256", "", "")
	flags.StringVar(&app, "app", "", "")
	flags.BoolVar(&noHeroku, "no-heroku", false, "")
	flags.BoolVar(&force, "force", false, "")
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
	if opt.connections < 1 || opt.connections > 64 {
		return fail("--connections must be between 1 and 64")
	}
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "c" || f.Name == "connections" {
			opt.maxConnections = opt.connections // exactly what was asked for
		}
	})
	checksum = strings.ToLower(strings.TrimSpace(checksum))
	if checksum != "" && !sha256Hex.MatchString(checksum) {
		return fail("--sha256 needs 64 characters, 0-9 and a-f")
	}
	if app != "" && !appName.MatchString(app) {
		return fail("%q is not a Heroku app name", app)
	}

	scr := &screen{out: out, fancy: isTerminal(out)}
	lines := &lineReader{src: in}
	if len(links) == 0 {
		done := scr.ask("Paste the download link: ")
		line, err := lines.next(ctx)
		done()
		if err != nil || strings.TrimSpace(line) == "" {
			fmt.Fprintln(out)
			return fail("no link given (see edl --help)")
		}
		links = append(links, line)
	}
	link, err := parseLink(links[0])
	if err != nil {
		return fail("%v", err)
	}

	src := &linkSource{link: link, say: scr.say}
	if app == "" {
		app = link.herokuApp()
	}
	if !noHeroku && (app != "" || link.onS3 && strings.HasSuffix(link.key, ".dump")) {
		src.renewers = append(src.renewers, herokuRenewer{app: app, key: link.key, say: scr.say})
	}
	if isTerminal(in) {
		src.renewers = append(src.renewers, promptRenewer{lines: lines, ask: scr.ask})
	}

	j := &job{opt: opt, link: src, screen: scr, output: output, sha256: checksum, force: force}
	err = j.run(ctx)
	if err == nil {
		return 0
	}
	scr.mu.Lock()
	scr.clear()
	scr.mu.Unlock()
	partial := ""
	if _, statErr := os.Stat(j.statePath()); j.dest != "" && statErr == nil {
		partial = " Progress is saved: run edl again with a link to the same file to continue."
	}
	switch {
	case ctx.Err() != nil:
		fmt.Fprintln(os.Stderr, "edl: stopped."+partial)
		return 130
	case errors.Is(err, errNoNewLink):
		return fail("the server refused the link. It may have expired, or need a login.%s", partial)
	}
	return fail("%v.%s", err, partial)
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

func destination(output, name string) (string, error) {
	if output == "" {
		output = "."
		if home, err := os.UserHomeDir(); err == nil {
			if info, err := os.Stat(filepath.Join(home, "Downloads")); err == nil && info.IsDir() {
				output = filepath.Join(home, "Downloads")
			}
		}
	}
	info, err := os.Stat(output)
	if (err == nil && info.IsDir()) || strings.HasSuffix(output, "/") {
		output = filepath.Join(output, name)
	}
	if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
		return "", err
	}
	return filepath.Abs(output)
}
