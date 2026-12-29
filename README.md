# easy-downloader

`edl` downloads files fast from any `http` or `https` link, on macOS, Linux
and Windows.

A normal download uses one connection, and starts over or gives up when
something goes wrong. `edl` uses many connections, moves idle ones to the
slowest part, continues after a failure, and keeps going when a short-lived
link expires.

## Install or update

### macOS and Linux

```sh
curl -fsSL https://raw.githubusercontent.com/rksazid/edl/main/install.sh | sh
```

This puts one file in `~/.local/bin`, without `sudo`. If that folder is not on
your `PATH`, the installer prints the line to add.

### Windows

Download
[edl-windows-amd64.exe](https://github.com/rksazid/edl/releases/latest/download/edl-windows-amd64.exe)
and double-click it. It opens `edl` as a page in your browser. Keep the black
window open while you use it. Computers with an ARM processor can use
[edl-windows-arm64.exe](https://github.com/rksazid/edl/releases/latest/download/edl-windows-arm64.exe).

The file is not signed, so Windows may warn about it the first time. To start it
anyway, choose "More info" and then "Run anyway".

To use it on the command line, rename it to `edl.exe`, put it in a folder that is
on your `PATH`, and run `edl` as described below. To update, download it again.

### Older versions

This tool used to be called `bdl`. To remove the old one, run
`rm ~/.local/bin/bdl`. `edl` starts its unfinished downloads over.

## Use

Copy a download link, then:

```sh
edl
```

Paste the link when it asks. You can also pass it directly, but keep the quotes,
because links often contain `&`:

```sh
edl "https://..."
```

The file goes to `~/Downloads`, or the current folder if you have none. Only you
can read it, until you change its permissions. On Windows, the folder decides who
can read it.

If you prefer a window to a command line:

```sh
edl --ui
```

This opens `edl` as a page in your browser. It has a field for the link and
every option from the table below. While a file downloads, it shows which parts
have arrived, and you can stop and continue. When a link expires, it asks for a
new one there. Afterwards it can show the file in its folder. A link or options
after `--ui` fill in the form. Press Ctrl+C in the terminal to quit.

The page is for your computer only. Other computers cannot reach it, and other
web sites cannot use it.

| Option | Meaning |
|---|---|
| `-o PATH` | File or folder to save to |
| `-c N` | Parallel connections, 1 to 64 (default 16, and up to 32 while that helps) |
| `--sha256 HEX` | Check the file against this SHA-256 checksum |
| `--force` | Replace a file that already exists |
| `--app NAME` | Heroku backups: app to ask for a new link (default: read from the link) |
| `--no-heroku` | Heroku backups: never use the Heroku CLI |

**Interrupted?** Run `edl` again with a link to the same file on the same site.
It continues where it stopped, if the server can send parts of a file.

## Which links work

Any link that gives you the file itself: release pages, mirrors, CDNs, and
signed links from S3, Google Cloud Storage, Azure and CloudFront.

| Server | What `edl` does |
|---|---|
| Can send parts of a file | Uses many connections, and can resume |
| Allows only a few connections | Uses as many as the server allows |
| Asks to slow down | Waits as long as the server asks |
| Cannot send parts, or does not say the size | Uses one connection, and starts over if it fails |

Pages that need a login, video sites and torrents do not work.

## When a link expires

Signed links can expire within a minute. Running downloads may finish, but the
server refuses new connections. `edl` then asks you to paste a new link to the
same file, and continues on open connections while it waits.

For Heroku database backups on S3 it can get the new link itself. If you are
logged in to the Heroku CLI, it runs `rake db_backups:download_url` on the app
that owns the backup. It works out the app from the link: `<app>/<file>.dump`,
or `database_backups/<app>-MM-DD-YYYY-<number>.dump`.

## What to expect

`edl` cannot go faster than your internet connection. It helps most when the
server is far away or limits the speed of each connection.

## Checks

The file gets its final name only when it is complete. `edl` checks the size
when the server gives one, your `--sha256` checksum, and the S3 checksum when
there is one. For PostgreSQL `.dump` files it also checks that `pg_restore` can
read them, if it is installed.

A signed link gives access to the file, so `edl` never shows it in errors or
writes its signature to disk. The saved progress of an unfinished download has
the address without the part after `?`. Some sites put a token in that address,
so only you can read the saved progress.

## Uninstall

```sh
rm ~/.local/bin/edl
```

On Windows, delete the `.exe` file.

## Development

Go, standard library only. The page for `edl --ui` is in `page/`, as plain HTML,
CSS and JavaScript, and is built into the program.

- [Architecture](docs/architecture.md): the parts and how they fit together
- [Flows](docs/flows.md): a download step by step, in diagrams
- [Design](docs/design.md): the reasons behind the choices

```sh
go test -race ./...
./build.sh dev      # builds all six targets into dist/
```

To release, push a tag such as `v0.2.0`. GitHub Actions tests, builds and
publishes it.

## License

[MIT](LICENSE)
