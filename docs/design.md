# Design of easy-downloader (`edl`)

This document gives the reasons. [architecture.md](architecture.md) describes the
parts, and [flows.md](flows.md) shows each step in diagrams.

**Why:** one connection is slow when the server is far away or limits each
connection, and a long download rarely survives a bad network. Signed links make
it worse: S3 accepts a request only while the link is valid, often 60 seconds,
but lets a running one finish. Download managers open new connections all the
time, so after a minute they lose them one by one.

**Goals:** any direct `http` or `https` link; fast; finish whenever the server
makes that possible; stay fast after a link expires; resume; one-line install on
macOS and Linux, one file to double-click on Windows; nothing else to install.
**Not goals:** a desktop app to install, several downloads at once,
torrents, video sites, pages that need a login, creating or restoring backups.

## Approaches considered

| Approach | Why not |
|---|---|
| Script around `aria2c` | Needs `aria2c` on each computer, and expired links still stop it |
| One tool for backups, one for the rest | The same engine twice |
| **One engine for every link** (chosen) | Backup features switch on only for backup links |

## How it works

**Pieces**
- The file is cut into one large piece per connection, because open connections
  survive expiry.
- An idle connection takes over the end of the piece that would finish last,
  sized so that both finish together. The first connection gives that part up
  only after the server accepts the new request, so an expired link never
  strands data.

**Number of connections**
- It starts at 16. Every 4 seconds it measures the speed, and adds 4 more, up to
  32, for as long as the last ones added at least 10%.
- A connection that is turned away (not just timed out) while others are open
  means the server allows no more than those. The limit drops to that number,
  and doubles again every 30 seconds.
- When no connection is open, the server or network is down. `edl` waits longer
  each time, at least as long as `Retry-After` says (5 minutes at most), and
  stops after 10 failures in a row. When data arrives, all connections return.

**Links**
- Redirects are followed once and remembered. When the address behind them stops
  working, `edl` goes back to the link itself.
- A new link just for speed is requested only when more than 90 seconds are
  left. A link that is needed to finish is always requested.
- A new link must be for the same site. On S3 that means the same bucket and
  path. Elsewhere the same file name is enough, because some sites put a token in
  the path.

**Same file**
- Every response must have the size and ETag the download started with. Mirrors
  may give one file different ETags, so outside S3 the same `Last-Modified` also
  counts.
- `<file>.part` holds the data and `<file>.part.json` lists what is missing.
  Resuming makes the same comparison, and needs the same site, because another
  site could copy the version. Progress is kept when it fails, because
  the new link may have been the wrong one.
- A server that cannot send parts gets one connection. If that fails, the
  download starts over.

**Safety**
- The file name comes from the server or the link. A name that would leave the
  folder, be hidden or contain control characters is not used. `--force` does
  not replace a file whose name only the server chose.
- The app name and backup path come from a pasted link and end up in a command
  on a Heroku dyno, so both must match strict patterns.

## On Windows

- A double-click opens the page, as `--ui` does. A window that asks for a link
  would close with the download, before anybody can read how it went.
- Windows does not rename open files, so the file is closed just before it gets
  its final name.
- Files with gaps must be marked as such. Otherwise the first write near the end
  waits until Windows has filled everything before it with zeros.
- Names that Windows gives a special meaning, such as `NUL` or `a:b`, are not
  used.
- Files have no owner-only permissions there. They are as private as the folder
  they are in, and the folders of a user are private.

## In the browser (`edl --ui`)

**Why:** for many people a window is easier than a command line, and a picture
of the parts arriving says more than one line of text.

| Approach | Why not |
|---|---|
| A desktop window | Needs libraries for each system, so no longer one file that builds anywhere |
| A full-screen terminal program | Still a terminal, and the standard library has little for it |
| **A page that `edl` serves to the browser** (chosen) | Every computer has a browser, and the standard library has the server |

- `edl --ui` serves the page at `127.0.0.1` on a free port, opens the browser and
  runs until Ctrl+C. A link and options on the command line fill in the form.
- The page and the terminal are two displays of the same download. Both get the
  same messages, and both can be asked for a new link.
- One download at a time. The page asks every 0.4 seconds how it is going, and
  draws the missing parts of the file as gaps that close.
- Stop keeps the progress. Quitting `edl` during a download does the same.

**Safety**
- Any web site can make the browser send requests to this computer. So `edl`
  makes a random token for each run and puts it after the `#` of the address,
  which the browser does not send anywhere. The page must send it in a header
  with every request, and another site can neither read it nor send that header.
- Everyone on a computer can see the arguments of a running command. So the
  browser is started with a file that only its owner can read, which sends it
  on to the address. The file is removed when `edl` quits.
- Requests must be for `127.0.0.1` itself, because a site can point its own name
  at this computer.
- About a download, the page is told the file name and the progress, never the
  link.
- The page loads nothing from the internet, and a content security policy keeps
  it that way.
