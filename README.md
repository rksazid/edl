# easy-downloader

`edl` downloads files fast from any `http` or `https` link, on macOS and Linux.

A normal download uses one connection, and starts over or gives up when
something goes wrong. `edl` uses many connections, moves idle ones to the
slowest part, continues after a failure, and keeps going when a short-lived
link expires.

## Install or update

```sh
curl -fsSL https://raw.githubusercontent.com/rksazid/easy-downloader/main/install.sh | sh
```

This puts one file in `~/.local/bin`, without `sudo`. If that folder is not on
your `PATH`, the installer prints the line to add.

This tool used to be called `bdl`. To remove the old one, run
`rm ~/.local/bin/bdl`. `edl` can continue its unfinished
S3 downloads.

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
can read it, until you change its permissions.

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

It never writes the link to disk or shows it in errors, because a signed link
gives access to the file.

## Uninstall

```sh
rm ~/.local/bin/edl
```

## Development

Go, standard library only.

```sh
go test -race ./...
./build.sh dev      # builds all four targets into dist/
```

To release, push a tag such as `v0.2.0`. GitHub Actions tests, builds and
publishes it.
