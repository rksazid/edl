# How a download works, step by step

[architecture.md](architecture.md) describes the parts that appear here, and
[design.md](design.md) the reasons. The numbers are the defaults from
`defaultOptions` in `engine.go`.

1. [From start to finish](#from-start-to-finish)
2. [Asking about the file](#asking-about-the-file)
3. [What each connection does](#what-each-connection-does)
4. [Helping the slowest connection](#helping-the-slowest-connection)
5. [How many connections](#how-many-connections)
6. [When a link expires](#when-a-link-expires)
7. [Stopping and resuming](#stopping-and-resuming)
8. [Servers that cannot send parts](#servers-that-cannot-send-parts)
9. [In the browser](#in-the-browser)

## From start to finish

`job.run` in `download.go` does this for the terminal and the page alike.

```mermaid
flowchart TB
    link["Read the link and options"] --> probe["Ask the server about the file"]
    probe --> dest["Choose where to save it"]
    dest --> exists{"Is the file<br/>already there?"}
    exists -->|"yes, without --force"| same{"Same size, and<br/>--sha256 matches?"}
    same -->|yes| already(["Already downloaded"])
    same -->|no| refuse(["Stop, and<br/>suggest --force"])
    exists -->|"no, or --force"| lock["Open and lock file.part"]
    lock --> saved{"Saved progress<br/>for this file?"}
    saved -->|yes| rest["Fetch only what is missing"]
    saved -->|no| cut["Cut the file into pieces"]
    rest --> space["Check the free disk space"]
    cut --> space
    space --> ranges{"Can the server<br/>send parts?"}
    ranges -->|yes| many["Many connections"]
    ranges -->|no| single["One connection"]
    many --> check["Check size and checksums"]
    single --> check
    check -->|right| rename["Rename file.part to file"] --> done(["Saved"])
    check -->|wrong| again(["Stop, and start over next time"])
    many -->|"failed or stopped"| keep(["Keep the progress"])
    single -->|"failed or stopped"| drop(["Remove file.part"])
```

The checks at the end are the size, the `--sha256` checksum if there is one, and
the S3 checksum if the ETag is an MD5. For a PostgreSQL `.dump` file, `pg_restore`
also tries to read it. If it cannot, that is only a warning.

## Asking about the file

`engine.probe` asks for the first byte with a normal `GET`, because signed links
often refuse `HEAD`.

```mermaid
flowchart TB
    ask["GET, only byte 0"] --> answer{"Answer"}
    answer -->|"206 with the full size"| parts["Server can send parts"]
    answer -->|"200, or 206 without the full size"| whole["One connection only.<br/>The size may be unknown"]
    answer -->|"401 or 403"| newlink["Get a new link"] --> ask
    answer -->|"408, 429, 5xx,<br/>or no connection"| wait["Wait, longer each time"] --> ask
    answer -->|"416"| empty(["Stop: the file is empty"])
    answer -->|"other 4xx"| stop(["Stop"])
    parts --> note["Remember size, ETag, Last-Modified,<br/>file name and redirect target"]
    whole --> note
```

It gives up when it still cannot connect after 10 more tries.

If the link redirects, later requests go straight to where it led. When that
address stops working, `edl` goes back to the link itself. The server's `Date`
header corrects a wrong clock on this computer, so that expiry times are right.

## What each connection does

`engine.run` starts the workers, and each repeats the loop below until nothing is
left. `engine.next` chooses the work, and `engine.fetch` does it.

```mermaid
flowchart TB
    next{"Anything<br/>missing?"}
    next -->|no| finish(["Worker ends"])
    next -->|yes| allowed{"May another<br/>connection open?"}
    allowed -->|no| sleep["Wait until something changes"] --> next
    allowed -->|yes| free{"A piece without<br/>a connection?"}
    free -->|yes| fetch["Fetch it"]
    free -->|no| slow{"A piece large<br/>enough to split?"}
    slow -->|no| sleep
    slow -->|yes| works{"Does the link<br/>still work?"}
    works -->|yes| split["Ask for the end<br/>of the slowest piece"] --> fetch
    works -->|no| worth{"More than 90 s left<br/>at this speed?"}
    worth -->|yes| renew["Get a new link"] --> next
    worth -->|no| sleep
    fetch --> result{"Result"}
    result -->|complete| next
    result -->|"401 or 403"| refused["Get a new link,<br/>unless it was only for a split"] --> next
    result -->|"lost, busy or too slow"| retry["Put the piece back.<br/>Maybe lower the limit or wait"] --> next
    result -->|"file changed, disk error,<br/>other 4xx"| fatal(["Stop all workers"])
```

A download starts with one piece per connection: 16, or fewer when the file is
smaller than 32 MB, because pieces are at least 2 MB. Every answer must have the
same size and version as the first one. A connection that sends nothing for 20
seconds is closed.

## Helping the slowest connection

When a worker has nothing to do, it takes over the end of the piece that would
finish last. The first connection gives that part up only after the server has
agreed to send it to the second.

```mermaid
sequenceDiagram
    participant A as Slow worker
    participant P as Piece 0 to 100 MB
    participant B as Idle worker
    participant S as Server
    A->>S: GET 0 to 100 MB
    S-->>A: data, slowly
    Note over P: 20 MB have arrived
    B->>P: Claim it. Plan to take 40 to 100 MB
    B->>S: GET 40 to 100 MB
    alt Server agrees
        S-->>B: 206
        B->>P: The piece now ends at 40 MB
        S-->>B: data, faster
        Note over A,B: Both finish at about the same time
    else Refused or failed
        S-->>B: 403
        B->>P: Drop the claim
        Note over A: Still has all of 0 to 100 MB
    end
```

The split point depends on how fast the slow worker is, compared with the average
connection. In this example it is three times slower, so it keeps 20 MB of the
80 MB that are left. Only a piece with at least 4 MB left is split, so both parts have at
least 2 MB.

## How many connections

`engine.limit` is the number of connections that may be open. `adjust` raises it
and `turnedAway` lowers it.

```mermaid
stateDiagram-v2
    state "Growing: 16, 20, 24, 28, 32" as Growing
    state "Steady" as Steady
    state "Lowered to what the server allows" as Lowered
    state "Nothing open: waiting" as Waiting
    [*] --> Growing
    Growing --> Growing: at least 10% faster, 4 more
    Growing --> Steady: not faster, or 32 reached
    Growing --> Lowered: one turned away while others are open
    Steady --> Lowered: one turned away while others are open
    Lowered --> Lowered: every 30 s, twice as many
    Lowered --> Steady: 16 again
    Growing --> Waiting: all failed
    Steady --> Waiting: all failed
    Lowered --> Waiting: all failed
    Waiting --> Steady: data arrives
    Waiting --> [*]: more than 10 failures in a row
```

- Each measurement takes 4 seconds. The first 2 let new connections get up to
  speed and do not count.
- After the server has turned a connection away, the limit climbs back to 16 at
  most.
- When data arrives after an outage, at least 16 connections may open again. If
  growing had not ended before the outage, it goes on.
- A timeout does not lower the limit. It says more about the network than about
  the server.
- While waiting, the pause doubles from 0.5 to 30 seconds. If the server sends
  `Retry-After`, `edl` waits at least that long, up to 5 minutes.
- With `-c N`, the limit starts at `N` and does not grow beyond it.

## When a link expires

The server refuses new requests, but open connections go on. `linkSource.replace`
gets one new link for everybody.

```mermaid
sequenceDiagram
    participant W1 as Worker 1
    participant W2 as Worker 2
    participant L as linkSource
    participant H as Heroku CLI
    participant P as Person
    participant S as Server
    W1->>S: GET with link 0
    S-->>W1: 403
    W2->>S: GET with link 0
    S-->>W2: 403
    W1->>L: Replace link 0
    W2->>L: Replace link 0
    Note over W2,L: Waits for worker 1
    Note over S: Open connections keep receiving
    opt Heroku backup on S3
        L->>H: rake db_backups:download_url
        H-->>L: New link, or a reason why not
    end
    opt Still no new link
        L->>P: Paste a new link
        P-->>L: New link
    end
    L->>L: Same site and same file?
    L-->>W1: Link 1 is ready
    L-->>W2: Already replaced
    W1->>S: GET with link 1
    S-->>W1: 206
```

- A pasted link for another site or file is refused, and the person can try
  again.
- If the server refuses the new link too, before it ever worked, `edl` stops
  asking. The person probably has no access to the file.
- If nobody gives a new link, that answer counts for every connection that is
  waiting, so the person is asked once. Open connections still finish. If that
  completes the file, the download succeeds.
- The terminal asks only when a person can answer. In a script, `edl` does not
  wait for a link.

## Stopping and resuming

Progress is saved every 10 seconds, and when a download stops or fails.
`saveState` first notes what is missing, and then makes sure the data is on disk.
In the worst case a few bytes are fetched twice, but none are ever assumed to be
there.

The next run compares the saved progress with what the server says now
(`loadPieces`):

```mermaid
flowchart TB
    file{"file.part.json exists, and<br/>the server can send parts?"}
    file -->|no| fresh(["Start from the beginning"])
    file -->|yes| size{"Same size, on the server<br/>and on disk?"}
    size -->|no| over(["Say so, and start over"])
    size -->|yes| version{"Same version?"}
    version -->|no| over
    version -->|yes| site{"Same site?"}
    site -->|no| over
    site -->|yes| path{"Same path?"}
    path -->|yes| resume(["Continue with the missing parts"])
    path -->|no| other{"Outside S3, and the server<br/>gives a version?"}
    other -->|yes| resume
    other -->|no| over
```

The version is the ETag. Outside S3, the same `Last-Modified` also counts, because
mirrors may give one file different ETags.

## Servers that cannot send parts

`runSingle` in `download.go` uses one connection.

```mermaid
flowchart TB
    get["GET the whole file,<br/>from the first byte"] --> result{"Result"}
    result -->|complete| done(["Continue with the checks"])
    result -->|"401 or 403"| renew["Get a new link"] --> get
    result -->|"lost, busy or too slow"| count{"More than<br/>10 failures?"}
    count -->|no| wait["Wait, longer each time"] --> get
    count -->|yes| stop(["Stop"])
    result -->|"size changed, disk error,<br/>other 4xx"| stop
```

If the server does not say the size, the file is complete when the connection
ends normally. When even that says nothing, `edl` warns that it cannot tell.

## In the browser

`edl --ui` runs the same `job` as the terminal. The page asks how it is going, and
`edl` never has to call the page.

```mermaid
sequenceDiagram
    actor P as Person
    participant B as Page in the browser
    participant E as edl on 127.0.0.1
    participant S as File server
    P->>E: edl --ui
    E->>E: Choose a free port and a random token
    E->>B: Open the address, token after the hash sign
    B->>E: GET /api/setup
    E-->>B: Options for the form
    P->>B: Paste a link and click Download
    B->>E: POST /api/download
    E->>S: Start the download
    loop Every 0.4 s while running
        B->>E: GET /api/state
        E-->>B: Progress and missing parts
    end
    opt The link expired
        E-->>B: needsLink is true
        P->>B: Paste a new link
        B->>E: POST /api/link
    end
    E-->>B: state is done
    P->>B: Click Show in folder
    B->>E: POST /api/show
    P->>E: Ctrl+C
    E->>E: Save progress if a download is running
```

A download in the page has one of four states:

```mermaid
stateDiagram-v2
    [*] --> running: Download
    running --> done: complete and checked
    running --> stopped: Stop, or Ctrl+C
    running --> failed: error
    stopped --> running: Continue
    failed --> running: Try again
    done --> [*]
```

Continue and Try again start a new `job` with the same form. It finds the saved
progress like any other run.
