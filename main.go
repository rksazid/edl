// Command bdl downloads database backups from S3 quickly, over many
// connections, and keeps going when the short-lived download link expires.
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
	"runtime"
	"strings"
	"syscall"
)

var version = "dev" // set by the release build

const usage = `bdl downloads database backups from S3, fast.

Usage:
  bdl                  asks for the link, so you do not need quotes
  bdl "<link>"         put the link in quotes: it contains & characters

Options:
  -o, --output PATH    file or folder to save to (default: ~/Downloads)
  -c, --connections N  parallel connections, 1 to 64 (default: 16)
      --app NAME       Heroku app to ask for a new link (default: read from the link)
      --no-heroku      never use the Heroku CLI, ask for a new link instead
      --force          replace a file that already exists
      --version        show the version

When a link expires, bdl gets a new one through your Heroku login, or asks you
to paste one. If a download is interrupted, run bdl again with a link to the
same backup and it continues where it stopped.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdin, os.Stdout))
}

func run(ctx context.Context, args []string, in *os.File, out *os.File) int {
	opt := defaultOptions()
	var output, app string
	var noHeroku, force, showVersion bool
	flags := flag.NewFlagSet("bdl", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&output, "o", "", "")
	flags.StringVar(&output, "output", "", "")
	flags.IntVar(&opt.connections, "c", opt.connections, "")
	flags.IntVar(&opt.connections, "connections", opt.connections, "")
	flags.StringVar(&app, "app", "", "")
	flags.BoolVar(&noHeroku, "no-heroku", false, "")
	flags.BoolVar(&force, "force", false, "")
	flags.BoolVar(&showVersion, "version", false, "")

	fail := func(format string, a ...any) int {
		fmt.Fprintf(os.Stderr, "bdl: "+format+"\n", a...)
		return 1
	}

	// The flag package stops at the first plain argument; allow any order.
	var links []string
	for rest := args; ; {
		if err := flags.Parse(rest); errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(out, usage)
			return 0
		} else if err != nil {
			return fail("%v (see bdl --help)", err)
		}
		if flags.NArg() == 0 {
			break
		}
		links, rest = append(links, flags.Arg(0)), flags.Args()[1:]
	}
	if showVersion {
		fmt.Fprintf(out, "bdl %s %s/%s\n", version, runtime.GOOS, runtime.GOARCH)
		return 0
	}
	if len(links) > 1 {
		return fail("one link at a time, please (see bdl --help)")
	}
	if opt.connections < 1 || opt.connections > 64 {
		return fail("--connections must be between 1 and 64")
	}
	if app != "" && !appName.MatchString(app) {
		return fail("%q is not a Heroku app name", app)
	}

	scr := &screen{out: out, fancy: isTerminal(out)}
	lines := &lineReader{src: in}
	if len(links) == 0 {
		done := scr.ask("Paste the backup link: ")
		line, err := lines.next(ctx)
		done()
		if err != nil || strings.TrimSpace(line) == "" {
			fmt.Fprintln(out)
			return fail("no link given (see bdl --help)")
		}
		links = append(links, line)
	}
	link, err := parseLink(links[0])
	if err != nil {
		return fail("%v", err)
	}
	dest, err := destination(output, link.fileName)
	if err != nil {
		return fail("%v", err)
	}

	src := &linkSource{link: link, say: scr.say}
	if app == "" {
		app = link.herokuApp()
	}
	if !noHeroku {
		src.renewers = append(src.renewers, herokuRenewer{app: app, key: link.key, say: scr.say})
	}
	if isTerminal(in) {
		src.renewers = append(src.renewers, promptRenewer{lines: lines, ask: scr.ask})
	}

	err = job{opt: opt, link: src, screen: scr, dest: dest, force: force}.run(ctx)
	if err == nil {
		return 0
	}
	scr.mu.Lock()
	scr.clear()
	scr.mu.Unlock()
	partial := ""
	if _, statErr := os.Stat(dest + ".part.json"); statErr == nil {
		partial = " Progress is saved: run bdl again with a link to the same backup to continue."
	}
	switch {
	case ctx.Err() != nil:
		fmt.Fprintln(os.Stderr, "bdl: stopped."+partial)
		return 130
	case errors.Is(err, errNoNewLink):
		return fail("the link has expired and there is no new one.%s", partial)
	}
	return fail("%v.%s", err, partial)
}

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
