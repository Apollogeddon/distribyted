---
title: Integration
weight: 4
---

Distribyted is designed to work seamlessly with existing automation and media tools. This guide explains how to set up these integrations.

## Automation Tools (Radarr, Sonarr, Prowlarr)

Distribyted provides a **qBitTorrent-compatible API (v2)**, allowing it to act as a drop-in replacement for a standard torrent client.

### 1. Connection Settings
In your automation tool (e.g., Radarr), add a new "qBitTorrent" download client with the following settings:

- **Host**: `localhost` (or the IP where Distribyted is running)
- **Port**: `4444` (Default HTTP port)
- **Username**: the value configured under `http.user` in your YAML config
- **Password**: the value configured under `http.pass` in your YAML config

### 2. Categories and Routes
In Radarr/Sonarr, the **Category** field corresponds directly to a **Route** in Distribyted.
- If you set the category to `Movies`, Distribyted will add the torrent to the `Movies` route.
- If the route doesn't exist in your YAML config, Distribyted will create it dynamically.

### 3. Path Mapping
Automation tools expect the download client to report where the files are stored. Distribyted reports the FUSE mount path (e.g., `/distribyted-data/mount/Movies/FileName`).
- Ensure the automation tool has access to the same FUSE mount path or use **Remote Path Mappings** if they are running on different machines/containers.

---

## Media Servers (Plex, Jellyfin, Emby)

Because Distribyted exposes torrents as a standard filesystem, media servers see them as local files.

### 1. Mount the Filesystem
Ensure Distribyted is running and the filesystem is mounted via FUSE.
- **Linux**: Usually at `/distribyted-data/mount` or your configured path.
- **Windows**: Usually mounted as a drive letter or a directory via WinFsp.

### 2. Add Libraries
In your media server (e.g., Plex):
1. Add a new Library (e.g., "Movies").
2. Point the library to the specific route folder inside the mount point (e.g., `/distribyted-data/mount/Movies`).

### 3. Optimization Settings
Media servers often perform "Deep Analysis" or "Thumbnail Generation" which involves reading the entire file.
- **Disable Automatic Analysis**: To prevent Distribyted from downloading the entire torrent library at once, it is highly recommended to disable automatic media analysis and thumbnail generation in your media server.
- **On-Demand Only**: Only allow the media server to analyze a file when it is actually being played.

---

## HTTP API

Every route but `/login`, `/api/v2/auth/login`, `/healthz` and `/readyz` needs a session: a browser signs in at `/login`, and an API client posts `username` and `password` to `/api/v2/auth/login` and sends back the `SID` cookie it sets. With `http.disable_auth: true`, none does.

### Native API

| Route | What it does |
| --- | --- |
| `GET /api/status` | Cache use (`cacheItems`, and `cacheFilled` and `cacheCapacity` in MB) and the bytes downloaded and uploaded (`torrentStats`). |
| `GET /api/routes` | Each route with its torrents and their health, pieces and peers. |
| `POST /api/routes/:route/torrent` | Adds a torrent to a route, from a JSON body `{"magnet": "magnet:?..."}`. |
| `DELETE /api/routes/:route/torrent/:torrent_hash` | Removes a torrent from a route. |
| `GET /api/servers` | Each configured server: its name, folder, current magnet, state, peers and seeds. |
| `GET /api/links` | The links: each with its `oldPath`, `newPath`, `isDir` and the `route` its target falls under. |
| `POST /api/links` | Shows a file or folder at a second path, from `{"old_path": "...", "new_path": "..."}`. |
| `DELETE /api/links/*path` | Removes a link. |
| `GET /api/fs/*path` | Lists a folder of the virtual filesystem; a torrent's file has `ready`, set when its start and end are cached. |
| `DELETE /api/fs/*path` | Deletes a file or folder. |
| `POST /api/fs/mkdir` | Creates a folder, from `{"path": "..."}`. |
| `POST /api/fs/rename` | Renames or moves an entry, from `{"old_path": "...", "new_path": "..."}`. |
| `GET /api/log` | The end of the log file (the last 64 KiB). |

`GET /fs/*filepath` serves the files themselves over HTTP when `http.httpfs` is on, and `/debug/pprof/` the Go profiles when `http.pprof` is.

### qBittorrent-compatible API

Under `/api/v2`, for Radarr, Sonarr, Prowlarr and other clients of qBittorrent. It reports itself as qBittorrent 4.3.5. Pausing or resuming a torrent, and changing its category, are accepted but do nothing: a torrent stays in the route it was added to, and only downloads what's read.

| Route | What it does |
| --- | --- |
| `/auth/login`, `POST /auth/logout` | Signs in against `http.user` and `http.pass`, and out. |
| `/app/version`, `/app/webapiVersion`, `/app/preferences` | The version and preferences a client checks, with the mount as the save path and `dht` on unless `torrent.disable_dht` turns it off. Radarr and Sonarr refuse magnets without trackers when it's off. `POST /app/setPreferences` is accepted and changes nothing. |
| `/transfer/info`, `/transfer/speedLimitsMode` | Transfer speeds and totals, and the speed limits mode. `POST /transfer/toggleSpeedLimitsMode` is accepted and changes nothing. |
| `/torrents/info` | The torrents, narrowed by `hashes` (`hash1\|hash2`), `category` (an empty one matches torrents without a route) and `filter`, ordered by `sort` and `reverse`, and paged by `limit` and `offset`. A torrent is `metaDL` until its metadata arrives, then `uploading`, which clients take as complete: `filter` finds the first as `downloading` and the second as `completed` or `seeding`. One being saved to disk is `moving`, or `error` when that stopped. |
| `/torrents/properties` | The details of the torrent `hash`: its save path, size, pieces, peers and dates. Its seeding time counts from when it was added. |
| `/torrents/files` | The files of the torrent `hash`. A `priority` of `0` marks one that its folder leaves out. |
| `POST /torrents/filePrio` | Has the folder of the torrent `hash` leave out the files numbered in `id` (`0\|2\|5`) when `priority` is `0`, or list them again. A client can choose a few episodes of a season pack this way, so nothing reads the others. A file left out still opens by its path, so links to it go on working. |
| `POST /torrents/setLocation` | Saves the files of the torrents in `hashes` (`hash1\|hash2`, or `all`) to the folder `location`: see [below](#saving-a-torrent-to-disk). A `location` in the mount [streams them](#streaming-one-of-them) instead. |
| `/torrents/categories`, `POST /torrents/createCategory`, `POST /torrents/removeCategories` | Categories: one for each route, plus those a client creates. |
| `POST /torrents/add` | Adds the magnets in `urls`, and `.torrent` files uploaded in the form under any field name, to the route named by `category` (`torrents` when it's empty). |
| `POST /torrents/delete` | Removes the torrents in `hashes`, loaded or not, skipping any that aren't here. One from the configuration file or a watched folder can't be removed, as the next start would add it again: it answers `500` once that torrent has loaded, and is skipped before then. `deleteFiles=true` also removes the files saved to disk for them. |
| `/sync/maindata` | The torrents and categories in one response, for clients that poll it. |
| `POST /torrents/setCategory`, `/torrents/addTags`, `/torrents/pause`, `/torrents/resume` | Accepted and change nothing. |

### Saving a torrent to disk

`POST /torrents/setLocation` keeps a torrent for good: distribyted downloads the files it's streaming in full and writes them to `location`, then reports the torrent as finished and moved there. List the folders this may write to first:

```yaml
torrent:
  save_folders:
    - /media/films
```

```bash
curl -b cookies.txt http://localhost:4444/api/v2/torrents/setLocation \
  --data-urlencode "hashes=<hash>" --data-urlencode "location=/media/films"
```

It answers at once and the files follow in the background, three torrents at a time:

- **While it runs** the torrent is `moving`, with `progress` and `amount_left` for what's written and `save_path` still in the mount. Then it's `uploading`, with `save_path` at the new folder. If it stops, it's `error`, and the dashboard and the log say why. Asking again goes on from there, as does a restart.
- **Streaming comes first.** Nothing is downloaded for it while someone playing is short of data, and one piece at a time while they aren't. It uses none of the cache, and the mount reads what's written from there.
- **Files left out** with `torrents/filePrio` aren't written. One chosen later is added.
- **A file gets its name** once it's complete and has been read back against the torrent's hashes. Until then it's a hidden `.part` file beside it. A file that's there already is never replaced. If it's just what the torrent holds, as when the torrent was deleted without its files, it's used as it is, and never deleted; otherwise the torrent stops with an error, and goes on by itself once the name is free.
- **Free space is checked first.** Without room for the torrent, those being saved beside it and 1 GiB to spare, nothing is written. If something else fills the disk meanwhile, it stops with 512 MiB left, keeps what's written, and goes on by itself once there's room.
- **To stop,** set the location back to the mount, or to the torrent's folder in it. What was written is removed and the torrent goes on streaming. One that's finished stays where it is, and this answers `409`.
- **Deleting the torrent** leaves the files, unless `deleteFiles=true`. That removes only the files distribyted wrote and nobody has changed since. A new date alone, which Radarr and Sonarr can give the files they import, is no change: the file is checked against the torrent's hashes. When the last link to the torrent in the mount is deleted, a saved file goes too if it has a hard link elsewhere, such as the one Radarr or Sonarr makes when it imports: your library keeps the file, and deleting it there frees the space.

The answers are qBittorrent's: `400` without a `location`, `403` for a folder that can't be written to or isn't in `save_folders`, and `409` for one that can't be created. Setting another location once it's finished moves the files there, by copying, so it needs the room for both until it's done. Only torrents with version 1 hashes can be saved.

### Saving everything in a category

Give a route a `save_folder` and it's a category for ordinary downloads. Radarr and Sonarr each need only one qBittorrent client and one category, for what they download and what they [stream](#streaming-one-of-them):

```yaml
torrent:
  save_folders:
    - /media/downloads
routes:
  - name: films
    save_folder: /media/downloads
  - name: shows
    save_folder: /media/downloads
```

Set the client's category to the route's name, and turn on **Remove Completed** for it. Put the folder on the same disk as the library, so that importing takes no time or space.

- **A torrent is finished once it's all there.** Until then it's `queuedDL`, `downloading`, or `stalledDL` with nobody to get it from. Then it's `pausedUP` with its seeding limit reached, so Radarr and Sonarr import it, then remove it with its files.
- **It never streams unless it's told to.** While the folder is missing or can't be written to, adding a torrent fails.
- **Only what's added from then on is saved.** Torrents already in the route go on streaming, and a file that was moved into a library isn't downloaded again at the next start.
- **The same torrent can also be in a route that streams.** Deleting it through the API then removes only the download, and deleting the stream from the mount leaves the download.
- **Several routes can share one folder,** and `setLocation` can save there too. Files stay until nothing wants them any longer: a torrent in two such routes is deleted only from the one whose category the app lists, and one that was also saved with `setLocation` stays saved. Meanwhile its seeding limit isn't reached, so Radarr and Sonarr link or copy its files instead of moving them, and leave the torrent to you.
- **A torrent that's saved somewhere else already** isn't moved or downloaded again. It shows up as finished, with `save_path` where it is, so the app needs to be able to read that folder.
- **A torrent that's added again while it streams** is saved after all. As links in a library may still lead to the stream, its seeding limit isn't reached: Radarr and Sonarr link or copy its files, and leave the torrent.
- **To stop one,** delete the torrent, or stream it.

#### Streaming one of them

To stream a torrent instead, set its location to the mount, or to its route's folder in it:

```bash
curl -b cookies.txt http://localhost:4444/api/v2/torrents/setLocation \
  --data-urlencode "hashes=<hash>" --data-urlencode "location=/distribyted-data/mount/films"
```

- **At any time.** It works as the torrent is being added, before its metadata is there, while it's being saved and once it's finished. Asking again changes nothing.
- **It's then like any other stream:** `uploading`, with `save_path` in the mount, also after a restart. Nothing takes it for a finished download, so your app has to import or link it from the mount itself.
- **The files distribyted wrote for it are removed.** A hard link to them in a library stays, as do files that were there before, and those another route still wants. If Radarr or Sonarr could be importing a finished download at that moment, stop that first.
- **One that was saved for good** with `setLocation` stays once it's finished, and this answers `409`. So does a finished one from before distribyted recorded who a torrent was saved for.
- **To save it after all,** set its location to a folder, which can be the route's own. It stays `uploading` then, so Radarr and Sonarr don't remove it.
- **In several categories,** the route's folder says which of them is to stream it. The mount itself is the category that the app lists, or all of them if that isn't clear.

## Health Checks (Docker, Kubernetes)

The HTTP server answers two endpoints for health checks, without logging in and whatever `http.disable_auth` says. They return only `ok` or `not ready` as plain text, and nothing about torrents, routes or paths, and aren't written to the log.

| Endpoint | Answers `200 ok` when | Otherwise |
| :--- | :--- | :--- |
| `GET /healthz` | The process is up and the HTTP server is serving. | No answer |
| `GET /readyz` | The torrent client has started, the configured routes have loaded, the links, folders and files made in the mount are back (or `torrent.add_timeout` plus 30 seconds has passed, so one torrent with no peers can't hold it up) and, when `fuse` is configured, the FUSE filesystem is mounted. | `503 not ready` |

The HTTP server starts only once the torrent client has started and the routes have loaded, so until then neither endpoint answers. Loading many torrents can take minutes, so give a liveness check a long enough start period (or a Kubernetes startup probe) not to restart distribyted while it loads. `/readyz` turns `503` again if the FUSE filesystem is unmounted.

The binary checks itself, so an image needs no `curl`: `distribyted healthcheck` exits `0` when `/healthz` answers `200`, and `distribyted healthcheck --ready` checks `/readyz`. It finds the server the way distribyted does, from `--http-port` (`DISTRIBYTED_HTTP_PORT`), else the `http` section of the configuration file (`--config`, `DISTRIBYTED_CONFIG`), which it reads but never creates, else port `4444`, and the address from `--http-ip` (`DISTRIBYTED_HTTP_IP`) or `http.ip`, calling `127.0.0.1` when that's `0.0.0.0`. The container image sets `DISTRIBYTED_HTTP_IP` and `DISTRIBYTED_WEBDAV_IP` to `0.0.0.0`, so both are reached through the published ports, and runs `distribyted healthcheck` as its `HEALTHCHECK`, every 30 seconds after a 5-minute start period. It doesn't see the container's command-line arguments, so set a configuration path or port through `DISTRIBYTED_CONFIG` or `DISTRIBYTED_HTTP_PORT` rather than `--config` or `--http-port`.

A Kubernetes pod can use the endpoints directly:

```yaml
livenessProbe:
  httpGet: { path: /healthz, port: 4444 }
startupProbe:
  httpGet: { path: /healthz, port: 4444 }
  periodSeconds: 10
  failureThreshold: 60
readinessProbe:
  httpGet: { path: /readyz, port: 4444 }
```

## End-to-End Workflow Example

1. **Prowlarr** finds a 4K movie and sends the magnet link to **Radarr**.
2. **Radarr** sends the magnet to **Distribyted** via the qBitTorrent API, using the category `Movies`.
3. **Distribyted** fetches the metadata and adds the movie to the `/Movies` virtual folder.
4. **Plex** sees a new file in `/distribyted-data/mount/Movies`.
5. When you click **Play** in Plex:
    - Plex requests the first few megabytes of the file.
    - Distribyted's VFS intercepts the request.
    - The Torrent Engine fetches those specific pieces from the swarm.
    - The movie starts playing almost instantly, while the rest of the file remains in the cloud.
