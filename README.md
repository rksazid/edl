# bdl

Downloads database backups from S3, fast, on macOS and Linux.

Backup links often expire after about a minute. S3 lets running downloads
finish, but refuses new connections, so a normal download manager starts fast
and then crawls. `bdl` uses many connections, moves idle ones to the slowest
part, and gets a new link when the old one expires.

## Install or update

```sh
curl -fsSL https://raw.githubusercontent.com/rksazid/bdl/main/install.sh | sh
```

This puts one file in `~/.local/bin`, without `sudo`. If that folder is not on
your `PATH`, the installer prints the line to add.

## Use

Copy a backup link, then:

```sh
bdl
```

Paste the link when it asks. You can also pass it directly, but keep the quotes,
because links contain `&`:

```sh
bdl "https://..."
```

The file goes to `~/Downloads`, or the current folder if you have none.

| Option | Meaning |
|---|---|
| `-o PATH` | File or folder to save to |
| `-c N` | Parallel connections, 1 to 64 (default 16) |
| `--app NAME` | Heroku app to ask for a new link (default: read from the link) |
| `--no-heroku` | Never use the Heroku CLI, ask for a new link instead |
| `--force` | Replace a file that already exists |

**Interrupted?** Run `bdl` again with any link to the same backup, even an
expired one. It continues where it stopped.

## How links are renewed

1. If you are logged in to the Heroku CLI, `bdl` runs
   `rake db_backups:download_url` on the app that owns the backup. It works out
   the app from the link: `<app>/<file>.dump`, or
   `database_backups/<app>-MM-DD-YYYY-<number>.dump`.
2. Otherwise it asks you to paste a new link. The download continues on open
   connections while it waits.

## What to expect

`bdl` cannot go faster than your internet connection. It helps most when S3 is
far away, because distance slows each single connection.

A backup can hold personal data. `bdl` makes the file readable only by you and
never writes the link to disk or shows it in errors. Delete dumps you no longer
need.

## Checks

The file gets its final name only when it is complete. `bdl` checks the size,
the S3 checksum when S3 provides one, and that `pg_restore` can read a `.dump`
file, if it is installed.

## Uninstall

```sh
rm ~/.local/bin/bdl
```

## Development

Go, standard library only.

```sh
go test -race ./...
./build.sh dev      # builds all four targets into dist/
```

To release, push a tag such as `v0.2.0`. GitHub Actions tests, builds and
publishes it.
