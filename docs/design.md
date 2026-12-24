# Design

**Why:** presigned backup links live for 60 seconds. S3 accepts a request only
while the link is valid, but lets a running one finish. Download managers open
new connections all the time, so after a minute they lose them one by one.

**Goals:** stay fast after the link expires; resume; one-line install on macOS
and Linux; nothing else to install.
**Not goals:** Windows, a graphical interface, listing or creating backups,
restoring them.

## Approaches considered

| Approach | Why not |
|---|---|
| Longer-lived links | Needs a deploy of every app, and a leaked link stays useful for longer |
| Script around `aria2c` | Needs `aria2c` on each laptop, and links still expire |
| **Own tool in Go** (chosen) | One file per system, works with today's links |

## How it works

- The file is cut into one large piece per connection, because open connections
  survive expiry.
- An idle connection takes over the end of the piece that would finish last,
  sized so that both finish together. The first connection gives that part up
  only after S3 accepts the new request, so an expired link never strands data.
- A new link just for speed is requested only when more than 90 seconds are
  left. A link that is needed to finish is always requested.
- `<file>.part` holds the data and `<file>.part.json` lists what is missing.
  Resuming requires the same key, size and ETag.
- The app name and backup path come from a pasted link and end up in a command
  on a Heroku dyno, so both must match strict patterns.
