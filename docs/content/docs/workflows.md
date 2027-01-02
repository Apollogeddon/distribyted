---
title: Workflows
description: Diagrams of signing in, adding a torrent, reading a file and opening an archive.
weight: 6
---

What happens inside distribyted when you sign in, add a torrent, read a file or open an archive.

## The parts and how they connect

The following diagram shows the relationship between external interfaces, the core management layers, and the BitTorrent swarm.

```mermaid
graph TD
    subgraph "External Interfaces"
        UI[Web Dashboard]
        API[qBittorrent API]
        FUSE[FUSE Mount]
        DAV[WebDAV]
    end

    subgraph "distribyted Core"
        VFS[Virtual Filesystem - VFS]
        TS[Torrent Service]
        SM[Server Mode Manager]
    end

    subgraph "Data & Persistence"
        Engine[anacrolix/torrent Engine]
        Cache[Local Piece Cache]
        DB[Badger - Metadata/Magnets]
    end

    UI --> TS
    API --> TS
    FUSE --> VFS
    DAV --> VFS
    VFS --> TS
    TS --> Engine
    TS --> DB
    Engine --> Cache
    SM --> Engine
    SM --> DB
```

---

## Signing in

Every request to the Web UI, native API, qBittorrent-compatible API, and HTTPFS is gated behind a session cookie, except the two logins, static assets and the health checks. There are two ways to obtain that session, depending on the caller.

```mermaid
sequenceDiagram
    participant Browser as Browser (Web UI)
    participant Arr as Radarr/Sonarr (qBit client)
    participant HTTP as HTTP Server

    Note over Browser, HTTP: Browser flow
    Browser->>HTTP: GET /routes (no session cookie)
    HTTP-->>Browser: 302 Redirect to /login?next=/routes
    Browser->>HTTP: POST /login (password, next)
    HTTP->>HTTP: Validate credentials (constant-time)
    HTTP-->>Browser: 302 Redirect to /routes + Set-Cookie: SID
    Browser->>HTTP: GET /routes (with SID cookie)
    HTTP-->>Browser: 200 OK

    Note over Arr, HTTP: qBittorrent-compatible API flow
    Arr->>HTTP: POST /api/v2/auth/login (username, password)
    HTTP->>HTTP: Validate credentials (constant-time)
    HTTP-->>Arr: 200 "Ok." + Set-Cookie: SID
    Arr->>HTTP: POST /api/v2/torrents/add (with SID cookie)
    HTTP-->>Arr: 200 OK
    Note over Arr, HTTP: Missing/expired session on any /api/v2/* route -> 403,<br/>which real qBittorrent clients treat as "re-authenticate"
```

- Credentials are `http.user`/`http.pass`; if unset (and `http.disable_auth` isn't `true`), the server refuses to start rather than run open.
- WebDAV uses a separate, independent Basic Auth check against `webdav.user`/`webdav.pass` — it does not share the `SID` session.

---

## Adding a torrent

When you add a torrent via the Web UI or an automation tool like Radarr, the system follows this path:

1.  **Request**: The interface (Web UI or API) sends a magnet link or torrent file to the **Torrent Service**.
2.  **Metadata Fetch**: The system announces to trackers/DHT to find peers and download the torrent metadata (Info Dictionary).
3.  **VFS Integration**: Once metadata is available, the **VFS** dynamically creates a virtual structure for the torrent.
4.  **Availability**: The files appear in the FUSE mount and WebDAV interface as if they were already downloaded.

---

## Reading a file

This is the core "on-demand" workflow where data is streamed from the swarm as requested by an application.

```mermaid
sequenceDiagram
    participant App as Media Player (VLC/Plex)
    participant FUSE as FUSE Driver (cgofuse)
    participant VFS as Virtual Filesystem
    participant Engine as Torrent Engine
    participant Swarm as BitTorrent Swarm

    App->>FUSE: Open file & Read (Offset: 5GB, Length: 1MB)
    FUSE->>VFS: Translated Read Request
    VFS->>VFS: Calculate Torrent Pieces (e.g. #2500-#2505)
    VFS->>Engine: Priority Request for Pieces
    Engine->>Swarm: Download Piece #2500-#2505
    Swarm-->>Engine: Piece Data Received
    Engine-->>VFS: Data Available
    VFS-->>FUSE: Byte Stream
    FUSE-->>App: Data Delivered
```

1.  **Read Request**: An application requests a specific byte range of a file.
2.  **Piece Mapping**: The VFS identifies exactly which BitTorrent pieces contain that data range.
3.  **Swarm Request**: The Torrent Engine requests those pieces with the highest priority from connected peers.
4.  **Streaming**: As data arrives, it is passed back through the VFS to the requesting application.
5.  **Readahead**: Each reader asks for one piece's length past where it reads, from 4 MiB to 64 MiB, so the next piece is on its way before a player reaches it. Once a file has been read in order for 8 MiB, as a player does, it asks for more: a twentieth of the file, from 32 MiB to 256 MiB, and never more than an eighth of the piece cache. That carries play through pauses in what peers send. A jump goes back to one piece until reads go on in order again.
6.  **Preparing**: A file just linked into a library has its first 32 MiB and last 8 MiB downloaded with nothing reading it, and **Files** in the Library can do the same, or download a whole file, on demand.

---

## Adding, linking and removing

The following diagram maps the internal system calls and persistence steps triggered by common external actions.

```mermaid
sequenceDiagram
    participant User as User / Ext Tool
    participant API as API / FUSE Interface
    participant VFS as Virtual Filesystem (VFS)
    participant TS as Torrent Service
    participant DB as Badger (Persistence)
    participant Engine as Torrent Engine

    Note over User, Engine: All actions below require a valid session (SID cookie) or, for WebDAV, Basic Auth —<br/>see Signing in above. Omitted from individual steps for brevity.

    Note over User, Engine: Action: Add Torrent (Magnet/File)
    User->>API: Add Magnet Link (via UI/API)
    API->>TS: AddMagnet(Route, Magnet)
    TS->>Engine: Start Metadata Fetch
    Engine-->>TS: Metadata Ready (InfoHash)
    TS->>VFS: Register Torrent in Route
    TS->>DB: Persist Magnet & Route Mapping
    VFS-->>User: Files visible in /mount/Route/

    Note over User, Engine: Action: Create Virtual Link (ln)
    User->>API: ln /mount/A/file /mount/B/link
    API->>VFS: Link(oldpath, newpath)
    VFS->>VFS: Update Internal Node Tree
    VFS->>TS: Trigger OnLinkAdded Callback
    TS->>DB: Persist Link Mapping

    Note over User, Engine: Action: Remove Torrent
    User->>API: Delete Torrent
    API->>TS: Remove(Hash)
    TS->>DB: Delete Magnet Record
    TS->>VFS: Unregister Torrent
    VFS->>VFS: Remove that torrent's file nodes
```

- **Stored once it's ready**: A new torrent is stored in `magnetdb` once its metadata arrives, or once `add_timeout` passes with `continue_when_add_timeout` on. If distribyted stops before that, add it again.
- **Dynamic VFS**: The VFS does not require a restart to show new torrents. The `TorrentService` triggers a callback that injects the new file nodes directly into the active `ContainerFs`.
- **Only what was removed goes**: When a torrent is removed, the VFS deletes only the file nodes associated with that torrent's InfoHash, leaving other routes and links intact.

---

## Opening an archive

distribyted shows a `.zip`, `.rar` or `.7z` as a folder. A file in it is extracted to a temporary file as it is read.

```mermaid
sequenceDiagram
    participant User as User / File Explorer
    participant VFS as Virtual Filesystem (VFS)
    participant AFS as Archive Sub-FS (Zip/Rar)
    participant TFS as Torrent Filesystem
    participant Engine as Torrent Engine

    User->>VFS: Browse into "data.zip/"
    VFS->>VFS: Detect archive extension
    VFS->>AFS: Initialize Archive Handler
    AFS->>TFS: Read Archive Header (at specific offsets)
    TFS->>Engine: Fetch Header Pieces
    AFS-->>User: Show zip contents as folders/files
    
    User->>AFS: Read "internal_file.txt"
    AFS->>TFS: Request compressed byte range
    TFS->>Engine: Fetch specific pieces from swarm
    AFS->>AFS: Extract that file to a temporary one
    AFS-->>User: Deliver what was read
```

---

## The cache

To keep local disk usage low, distribyted uses a **Least Recently Used (LRU)** cache.

1.  **Incoming Data**: As pieces arrive from the swarm, they are written to the `metadata/cache` folder.
2.  **Usage**: The system tracks which pieces are being accessed by the VFS.
3.  **Capacity Check**: Once the total size of the cache reaches the `global_cache_size` (e.g., 2GB), the eviction process begins.
4.  **Eviction**: The oldest/least accessed pieces are deleted from the disk to make room for new data.
5.  **Re-download**: The torrent client isn't told of an eviction and still counts those pieces complete, so before each read reaches a new piece, the pieces it and its readahead cover are checked against the cache. Evicted ones are downloaded again ahead of the read, from the torrent's saved peers if it has none left, instead of stalling the read when it gets there.
6.  **Metadata Preservation**: Note that **Torrent Metadata** (the file list and piece hashes) is never evicted; only the actual file data pieces are cycled.

