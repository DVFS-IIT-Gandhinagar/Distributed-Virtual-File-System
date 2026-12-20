# Client-Side Caching & Change Notices

This document details the DVFS client caching architecture, split into its theoretical foundation (**In Essence**) and its concrete engineering realities (**Implementation Quirks**).

---

## 1. In Essence: The AFS Caching Model

### Whole-File Caching
DVFS adopts the client caching philosophy pioneered by the Andrew File System (AFS). Rather than transferring file data in small block-level requests over the network during every read call, the client fetches the entire file upon first access and caches it on the local filesystem.

Subsequent reads are served directly from local storage with **zero network latency and zero RPC overhead**.

```
[Client Application]
         |
         v
  [Check Cache]
    /         \
 (Hit)       (Miss)
  /             \
Read Local    Download Entire File
Cache File    into Local Cache File
                |
                v
          Mark Cached & Read
```

### Server-Pushed Change Notices
Local caching creates a cache coherence challenge: if User A updates a file that User B has cached, User B might read stale data.

DVFS resolves this the way AFS does, with a promise from the server to report changes:
- Each running client opens one long-lived `WatchEvents` stream to its FileServer.
- When anyone changes a directory, the FileServer sends a notice down the stream of every other client that is in that directory.
- The client's next command drops the outdated copy and lists the directory again.

While the stream is open, the client trusts its cache and cached reads need no network call. While it is down, the client asks the FileServer on every `ls` and `read` instead.


---

## 2. Implementation Quirks & Practical Realities

### 2.1 The CNode Tree Hierarchy
The client represents cached directory metadata as a tree of `CNode` structs (`internal/client/cache_handler.go`):

```go
type CNode struct {
    Name          string
    Type          domain.InodeType  // InodeTypeFile (0) or InodeTypeDirectory (1)
    fid           *domain.FID       // Remote File Identifier
    Size          uint64            // Cached file size in bytes
    children      map[string]*CNode // Child directory nodes
    contentCached bool              // True if file bytes are cached locally
    contentUID    string            // UUID matching ./.cache/<UUID>
    parent        *CNode            // Parent directory pointer
}
```

- **Tree Mirroring**: When navigating with `cd`, the client walks its local CNode tree.
- **Size Caching**: Unlike early development prototypes, file sizes are cached directly in `CNode.Size` and updated whenever `ListFilesAt` or upload operations execute.
- **In-Place Cache Merging**: When running `refresh` or re-entering a directory, `populateCurrentDirCache` merges server listings into existing CNodes. `cd` and `refresh` first drop the cached content of every file in the directory, because changes made while the user was elsewhere, or while the stream was down, were never announced. Old CNodes whose names still appear in the server listing are updated in-place, new server entries create fresh CNodes, and removed entries are dropped.

#### CNode Lifecycle State Machine

```mermaid
stateDiagram-v2
    [*] --> Populated: NewCacheHandler / ListDir(rootFID)
    Populated --> Stale: change notice received, or stream lost
    Populated --> Populated: cd / populateCurrentDirCache
    Populated --> Populated: refresh (in-place merge)
    Stale --> Populated: next ls, read, cd or viscache
    Populated --> Extended: upload / mkdir / create
    Extended --> Shrunk: delete / trash
```

#### CNode File Content Caching Transition

```mermaid
graph TD
    ROOT["Root CNode (mydrive)"]
    ROOT --> D["dir CNode"]
    ROOT --> B["file CNode\ncontentCached=false\ncontentUID=''"]
    B -->|"read (cache miss)"| C["file CNode\ncontentCached=true\ncontentUID=UUID"]
    C -->|"change notice"| E["file CNode\ncontentCached=false\ncontentUID=''"]
    E -->|"next read"| C
    ROOT --> F["file CNode\n(uploaded)"]
```

### 2.2 Local UUID Content Storage (`./.cache/`)
Cached files are stored in `./.cache/` relative to the client binary:
- Each cached file is given a unique version 4 UUID name (e.g., `./.cache/4a9c687e-85eb-42d3-9bc3-7a912bb0e182`).
- UUID naming prevents local path collisions when files with the same name exist in different directories or roots.
- On client exit (`exit`), `h.cacheHandler.ClearCache()` automatically unlinks all UUID files and removes `./.cache/`.

### 2.3 Change Notice Types
`WatchEvent` in `api/fileserver/fileserver.proto` has these types (server side in `internal/fileserver/watch.go`):

| Type | Sent when | `fid` |
|---|---|---|
| `WATCH_READY` | The stream is registered, once | none |
| `WATCH_FILE_UPDATED` | An upload finished | the file |
| `WATCH_ENTRY_ADDED` | A file or folder was created or restored | the directory |
| `WATCH_ENTRY_REMOVED` | A file or folder was deleted or trashed, or a failed upload was removed | the directory |

The client (`internal/client/watch.go`) queues the FID and prints a `[NOTIFY]` line. The next `ls`, `read`, `cd` or `viscache` drops the cached content and lists the directory again, so `refresh` is not needed. This keeps the cache tree on a single goroutine.

### 2.4 Who Gets a Notice
- **Directory Matching**: Only clients whose current directory is the one that changed.
- **Origin Exclusion**: The client that made the change is skipped. Streams are tracked per running client, so the same user's other client is told.
- **Access Checks**: The FileServer checks read access when the stream opens, before every notice and once a minute. Revoking a share ends the stream.
- **Slow Clients**: A client that falls 256 notices behind is disconnected. It reloads its directory when it reconnects.

### 2.5 When the Connection Fails

```mermaid
stateDiagram-v2
    [*] --> Live: Connect opens the stream
    Live --> Down: stream lost, or a ping goes unanswered
    Down --> Live: reopened in the background
    note right of Live: cache is trusted, notices mark what changed
    note right of Down: ls and read ask the FileServer every time
```

- **Detection**: Both sides ping a quiet connection every 20 seconds and close it when no answer arrives within 15 seconds. After a silent failure such as sleep or a network change, a stale cache can be trusted for at most 35 seconds.
- **Reconnecting**: The client retries after 1 second, backing off to 10 seconds. If the FileServer restarted or the login expired, it registers again first. Once the stream is back, the current directory is reloaded, because changes may have been missed.
- **Notices about the stream**: If the first retry fails, the shell prints that live updates are paused, and later that they are back.
- **Login lifetime**: An open stream counts as activity, so the 15-minute idle timeout does not end a login while the shell is open. The 12-hour limit still applies.
- **Leaving**: `exit`, `cd ..` at a root, and Ctrl+C close the stream and call `UnregisterClient`, which lowers the active connection count at once.

### 2.6 Terminal Prompt Safety (`SetNotifyWriter`)
Because notices arrive asynchronously over gRPC, printing alerts while the user is typing would corrupt the interactive readline prompt.
DVFS integrates notices with the readline library:
- When the REPL loop starts, it registers `rl.Stdout()` via `client.SetNotifyWriter(rl.Stdout())`.
- Notices write to this stream, which cleanly redraws the current input buffer and the `dvfs>` prompt on a new line.

### 2.7 Cache Inspection (`viscache`)
Users can visualize their client's in-memory CNode tree at any time using the `viscache` command:
```text
dvfs> viscache
Cache Structure:
- mydrive (directory)
  - documents (directory)
    - notes.txt (file (cached: true))
  - report.pdf (file (cached: false))
```

## Diagrams

For visual architecture maps, sequence diagrams, and flowcharts describing the client shell, change notices, and interactive state lifecycle, please refer to:
- [Client System Architecture Diagrams](./../diagrams/client_system.md)
