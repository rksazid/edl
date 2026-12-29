# Architecture of easy-downloader (`edl`)

This document describes the parts of `edl` and how they fit together. Two others
go with it:

- [flows.md](flows.md) follows a download step by step, with a diagram for each
  step.
- [design.md](design.md) gives the reasons behind the choices.

## Overview

`edl` is one Go program that uses only the standard library. There is no
background service, database or configuration file. Everything runs in one
process, which ends when the download does, or on Ctrl+C with `--ui`.

```mermaid
flowchart LR
    person(["Person"])
    subgraph computer["This computer"]
        terminal["Terminal"]
        browser["Browser"]
        edl["edl"]
        disk[("Disk")]
        heroku["Heroku CLI<br/>(optional)"]
        pgrestore["pg_restore<br/>(optional)"]
    end
    server["File server<br/>S3, CDN, mirror, ..."]
    dyno["Heroku app"]

    person --> terminal --> edl
    person --> browser
    browser <-->|"HTTP on 127.0.0.1<br/>only with --ui"| edl
    edl -->|"many GET requests,<br/>one part of the file each"| server
    edl -->|"file.part, then file"| disk
    edl -.->|"when a backup link expires"| heroku
    heroku -.-> dyno
    edl -.->|"can it read the .dump?"| pgrestore
```

Dotted lines are used only for Heroku and PostgreSQL backups.

## Layers

All Go code is in one package, `main`. The files form layers, and each one mostly
uses the layers below it.

```mermaid
flowchart TB
    subgraph start["Start"]
        main["main.go<br/>options, request"]
    end
    subgraph displays["Displays"]
        ui["ui.go<br/>terminal"]
        page["page.go<br/>local web server"]
        assets["page/<br/>HTML, CSS, JavaScript"]
    end
    subgraph one["One download"]
        download["download.go<br/>job: files, resume, checks"]
    end
    subgraph transfer["Transfer"]
        engine["engine.go<br/>connections and pieces"]
    end
    subgraph links["Links"]
        renew["renew.go<br/>current link, new links"]
        link["link.go<br/>reading a link"]
    end

    main --> ui
    main --> page
    page --- assets
    main --> download
    page --> download
    download --> engine
    engine --> renew
    renew --> link
```

| File | What it does | Start reading at |
|---|---|---|
| `main.go` | Reads the options, turns a `request` into a `job`, picks the exit code | `run`, `request.job` |
| `link.go` | Splits a link into site, path and file name, reads its expiry time, finds the Heroku app | `parseLink` |
| `renew.go` | Holds the current link, and gets a new one from Heroku or the person | `linkSource.replace` |
| `engine.go` | Asks the server about the file, and fetches it over many connections | `engine.probe`, `engine.run` |
| `download.go` | One download from start to finish: destination, saved progress, checks, final name. Also the transfer for servers that cannot send parts | `job.run` |
| `ui.go` | Messages and the progress line in the terminal | `screen` |
| `page.go` | Serves the page and its small API, and runs one download at a time | `servePage`, `page.ServeHTTP` |
| `system_unix.go`, `system_windows.go` | The same functions for each system: locking, free space, renaming, opening the browser | `lockFile` |
| `page/` | The page itself, built into the program with `go:embed` | `app.js` |

## Main types

Two interfaces keep the download apart from the way it is shown:

- `display` is where a download reports to.
- `renewer` is who can give it a new link.

The terminal uses a different type for each. In the page, `pageDownload` is both.

```mermaid
classDiagram
    direction LR
    class request {
        Link, Output, Connections
        SHA256, Force, App, NoHeroku
        check()
        job(display, renewer)
    }
    class job {
        dest, sha256, force
        run(ctx)
        saveState()
        loadPieces()
        check()
    }
    class engine {
        pieces, limit, speed
        probe(ctx)
        run(ctx, file)
        runSingle(ctx, file)
    }
    class piece {
        pos, end
        active
        from, claimed
    }
    class linkSource {
        link, gen, target
        address()
        replace(ctx, gen)
    }
    class fileLink {
        site, key, fileName
        expiresAt, onS3
        mayReplace(old)
    }
    class display {
        <<interface>>
        say()
        file()
        progress()
    }
    class renewer {
        <<interface>>
        renew(ctx)
    }
    class screen
    class pageDownload
    class herokuRenewer
    class promptRenewer

    request ..> job : makes
    job ..> engine : makes
    job --> linkSource
    job --> display
    engine --> linkSource
    engine "1" --> "*" piece
    linkSource --> fileLink
    linkSource --> "*" renewer
    display <|.. screen
    display <|.. pageDownload
    renewer <|.. pageDownload
    renewer <|.. herokuRenewer
    renewer <|.. promptRenewer
```

- **`request`** is what the person asked for. The command line and the form in
  the page both fill in this type, so both go through the same checks.
- **`piece`** is a part of the file that is still missing, from `pos` up to but
  not including `end`. `pos` moves forward as data arrives. The missing parts of
  all pieces together are the saved progress.
- **`linkSource`** counts links with `gen`. A connection that was refused says
  which `gen` it used. If the link was replaced in the meantime, it does not ask
  for another.

## What runs at the same time

```mermaid
flowchart TB
    run["job.run<br/>waits for the result"]
    subgraph perdownload["For each download"]
        workers["Workers<br/>one per possible connection, normally 32"]
        ticker["Ticker<br/>every 0.5 s: measures speed, changes the limit, wakes idle workers"]
        watch["Watcher<br/>shows progress every 0.25 s,<br/>saves it every 10 s"]
    end
    state[("Engine state<br/>pieces, limit, speed")]
    source[("linkSource<br/>current link")]
    part[("file.part")]

    run --> workers
    run --> ticker
    run --> watch
    workers <--> state
    ticker --> state
    watch -->|"reads"| state
    workers --> source
    workers -->|"write at their own position"| part
```

All workers exist from the start, but `limit` decides how many may hold a
connection. The others wait on `engine.wake`. With `--ui` there is also the web
server, and the download runs beside it.

| Lock | Protects | Note |
|---|---|---|
| `engine.mu` | Pieces, limit, speed, failures | Never held during network or disk work |
| `linkSource.mu` | The current link and redirect target | May be taken while holding `engine.mu`, never the other way around |
| `linkSource.renewing` | Getting a new link | Held the whole time, so only one new link is requested at once. Never taken while holding `engine.mu` |
| `page.mu` | Which download is current | May be held while taking `pageDownload.mu` |
| `pageDownload.mu`, `screen.mu` | What is shown | |

Workers write to `file.part` without a lock, because each has its own part of the
file. Just after a split, two of them can write the same few bytes. That is
harmless, because the bytes are equal.

## Files on disk

| File | Contents | Removed |
|---|---|---|
| `<file>.part` | The data. It has its full size from the start, with gaps | Renamed to `<file>` when complete |
| `<file>.part.json` | What is missing, and which file it belongs to | When the download is complete, or fails its checks |
| `<file>.part.json.tmp` | The next `.part.json`, renamed when it is written completely | At once |
| `edl-*/open.html` in the temporary folder | Sends the browser to the page. Only with `--ui` | When `edl` quits |

Only the owner can read these files. On Windows, that depends on the folder. A lock on `<file>.part` stops a second `edl`
from downloading the same file.

`<file>.part.json` looks like this:

```json
{
  "size": 1073741824,
  "etag": "\"9b2cf535f27731c974343645a3985328-128\"",
  "modified": "Tue, 01 Dec 2026 10:00:00 GMT",
  "site": "s3:my-bucket",
  "key": "my-app/backup.dump",
  "todo": [[52428800, 67108864], [120586240, 134217728]]
}
```

`site` and `key` come from the link the download started with. `key` is the path
without the part after `?`, where signed links have their signature. Some sites
put a token in the path instead, and then that token is in this file until the
download is complete.

Without parts support on the server there is no `.part.json`, and `.part` is
removed when the download fails.

## The page's API

`edl --ui` serves the files in `page/` and these requests. Each `/api/` request
needs the token of this run in the `X-Edl-Token` header. A `POST` needs a JSON
body of at most 64 KB.

| Request | Does | Answers |
|---|---|---|
| `GET /api/setup` | | Version, usual folder, and the options from the command line for the form |
| `GET /api/state` | | The current download: state, file, size, speed, missing parts, messages, and whether it needs a link |
| `POST /api/download` | Starts a download | 409 if one is running, 400 if the link or an option is wrong |
| `POST /api/link` | Gives the download a new link | 409 if it is not waiting for one |
| `POST /api/stop` | Stops the download and keeps its progress | |
| `POST /api/show` | Shows the finished file in its folder | 409 if there is no finished file |

An error has a status of 400 or higher and a body like `{"error": "..."}`, with
text that the page shows as it is.

## Failures

What `edl` does depends on the kind of failure, not on where it happens.

| Failure | Reaction |
|---|---|
| 401 or 403 | Get a new link |
| 408, 429, 5xx, lost connection, 20 seconds without data | Try again. Use fewer connections or wait longer, as [flows.md](flows.md#how-many-connections) shows |
| Any other 4xx | Stop |
| Another size or version than at the start | Stop, and keep the progress |
| Cannot write to disk | Stop, and keep the progress if possible |
| No new link | Finish the open connections, then stop and keep the progress |
| Wrong checksum | Stop, and start over next time |

| Exit code | Meaning |
|---|---|
| 0 | Done, or the file was already there. With `--ui`: quit while nothing was downloading |
| 1 | Failed, or an option was wrong |
| 130 | Stopped with Ctrl+C or `SIGTERM` during a download |

## What is not trusted

```mermaid
flowchart LR
    link["Pasted link"] --> c1["Strict patterns<br/>for app name and path"] --> h["Heroku command"]
    link --> c2["Safe file names only"]
    server["Server's answers"] --> c2 --> d["Disk"]
    server --> c3["Same size and version<br/>in every answer"] --> d
    newlink["New link"] --> c4["Same site and file"] --> dl["Running download"]
    sites["Other web sites"] --> c5["Host check and token"] --> p["The page's API"]
```

| From | Risk | Check |
|---|---|---|
| Link | Runs something else on Heroku | `appName` and `safeKey` in `link.go`. The app is only read from real S3 addresses (`s3Host`) |
| Link or server | Writes outside the folder, or to a hidden file | `safeName` |
| Server | Replaces a file or saved progress | `--force` does not cover a name only the server chose. `progressName` refuses `.part` names |
| New link | Mixes two files | `mayReplace`, then `sameVersion` for every answer |
| Other web sites | Control the page | `page.ServeHTTP` checks `Host` and the token, and sets a content security policy |
| Error messages | Reveal a signed link | `withoutLink` removes it from network errors |

[design.md](design.md) explains the reasons.

## Build, test and release

```mermaid
flowchart LR
    push["Push to main,<br/>or pull request"] --> ci["ci.yml on Linux, macOS, Windows<br/>vet, tests, build and try<br/>the installer or the .exe"]
    tag["Push a tag v*"] --> rel["release.yml<br/>tests"] --> build["build.sh<br/>macOS, Linux, Windows,<br/>arm64 and amd64"] --> gh["GitHub release<br/>6 programs and checksums.txt"]
    gh --> install["install.sh<br/>compares the checksum,<br/>then ~/.local/bin/edl"]
```

`build.sh` puts the tag into the program as its version.

The tests need no internet connection. They start servers of their own that
behave like real ones:

| File | Server | Covers |
|---|---|---|
| `download_test.go` | `fakeS3`: links that expire, slow, broken and hanging connections | Expiry, splitting, resuming, Heroku |
| `web_test.go` | `webServer`: limits on connections, no parts, no size, redirects | Number of connections, versions, file names, checksums |
| `page_test.go` | The real page, with a test in place of the browser | The API, its protection, stopping and continuing |
| `link_test.go` | None | Reading links |
| `system_windows_test.go` | None | File names and files with gaps on Windows |

## Where to make a change

| To | Change |
|---|---|
| Add an option | `request`, `run` and `usage` in `main.go`, the form in `page/index.html`, and `request()` and the last part of `app.js`, which fills in the form |
| Get new links from another service | Add a `renewer` in `renew.go`, and use it in `request.job` |
| Read the expiry time of another kind of link | `linkExpiry` in `link.go` |
| Tune connections, waiting or timeouts | `defaultOptions` in `engine.go` |
| Check finished files in another way | `job.check` in `download.go` |
| Save more progress information | `resumeFile` in `download.go`. Older files will not have it |
