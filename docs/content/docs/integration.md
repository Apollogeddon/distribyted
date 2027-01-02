---
title: Integration
description: Connect Radarr, Sonarr and Plex, use the HTTP API, and set up health checks.
weight: 4
---

Radarr, Sonarr and Prowlarr use distribyted as if it were qBittorrent, and Plex, Jellyfin and Emby read its files like any others.

## Radarr, Sonarr and Prowlarr

### Add it as a download client

Add a **qBittorrent** download client with these settings:

- **Host:** the address of the machine distribyted runs on, or the container's name if they share a Docker network.
- **Port:** `4444`, unless you changed `http.port`.
- **Username** and **Password:** `http.user` and `http.pass` from the configuration file.
- **Category:** the [route](../configuration/#routes) to add torrents to, such as `films`. One that isn't in the configuration file is made for you.

### Give them the same paths

distribyted tells them where a torrent's files are in its mount, such as `/distribyted-data/mount/films/`. They have to see the
mount under that same path. If they can't, add a **Remote Path Mapping** in their download client settings.

### Import without downloading

Put the library's folder inside the mount too, such as `/distribyted-data/mount/library`, and leave **Use Hardlinks instead of Copy**
on in Radarr and Sonarr. An import is then a link that takes no space. Copying it to another disk would download all of it.

To download a title for good instead, see [Saving everything in a category](#saving-everything-in-a-category).

## Plex, Jellyfin and Emby

Add a library and choose the folder that Radarr or Sonarr imports to, or a route's folder if you add torrents yourself.

Then turn off what reads whole files, as reading a file downloads it: preview and chapter thumbnails, the detection of
intros and credits, and loudness analysis.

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

Under `/api/v2`, for Radarr, Sonarr, Prowlarr and other clients of qBittorrent. It reports itself as qBittorrent 4.3.5. Changing a torrent's category is accepted but does nothing: a torrent stays in the route it was added to.

| Route | What it does |
| --- | --- |
| `/auth/login`, `POST /auth/logout` | Signs in against `http.user` and `http.pass`, and out. |
| `/app/version`, `/app/webapiVersion`, `/app/preferences` | The version and preferences a client checks, with the mount as the save path and `dht` on unless `torrent.disable_dht` turns it off. Radarr and Sonarr refuse magnets without trackers when it's off. `POST /app/setPreferences` takes the speed limits (`dl_limit`, `up_limit`, `alt_dl_limit`, `alt_up_limit`) and the scheduler (`scheduler_enabled` and its times, every day), and leaves out the rest. |
| `/transfer/info` | Transfer speeds and totals, and the limits in force. |
| `/transfer/speedLimitsMode`, `POST /transfer/toggleSpeedLimitsMode`, `POST /transfer/setSpeedLimitsMode` | Whether the alternative speeds are on (`1`), and turning them on or off. They're `torrent.slower_download_limit` and `torrent.slower_upload_limit`: until one is set, turning them on slows nothing. |
| `/transfer/downloadLimit`, `/transfer/uploadLimit`, `POST /transfer/setDownloadLimit`, `POST /transfer/setUploadLimit` | The limits in force, in bytes a second, and changing them with `limit`: the alternative ones while those are on. |
| `/torrents/info` | The torrents, narrowed by `hashes` (`hash1\|hash2`), `category` (an empty one matches torrents without a route) and `filter`, ordered by `sort` and `reverse`, and paged by `limit` and `offset`. A torrent is `metaDL` until its metadata arrives, then `uploading`, which clients take as complete: `filter` finds the first as `downloading` and the second as `completed` or `seeding`. One being saved to disk is `moving`, or `error` when that stopped. |
| `/torrents/properties` | The details of the torrent `hash`: its save path, size, pieces, peers and dates. Its seeding time counts from when it was added. |
| `/torrents/files` | The files of the torrent `hash`. A `priority` of `0` marks one that its folder leaves out. |
| `POST /torrents/filePrio` | Has the folder of the torrent `hash` leave out the files numbered in `id` (`0\|2\|5`) when `priority` is `0`, or list them again. A client can choose a few episodes of a season pack this way, so nothing reads the others. A file left out still opens by its path, so links to it go on working. |
| `POST /torrents/setLocation` | Saves the files of the torrents in `hashes` (`hash1\|hash2`, or `all`) to the folder `location`: see [below](#saving-a-torrent-to-disk). A `location` in the mount [streams them](#streaming-one-of-them) instead. |
| `/torrents/categories`, `POST /torrents/createCategory`, `POST /torrents/removeCategories` | Categories: one for each route, plus those a client creates. |
| `POST /torrents/add` | Adds the magnets in `urls`, and `.torrent` files uploaded in the form under any field name, to the route named by `category` (`torrents` when it's empty). |
| `POST /torrents/delete` | Removes the torrents in `hashes`, loaded or not, skipping any that aren't here. One from the configuration file or a torrent folder can't be removed, as the next start would add it again: it answers `500` once that torrent has loaded, and is skipped before then. `deleteFiles=true` also removes the files saved to disk for them. |
| `/sync/maindata` | The torrents and categories in one response, for clients that poll it. |
| `POST /torrents/pause`, `POST /torrents/resume` | Pauses the torrents in `hashes` (`hash1\|hash2`, or `all`), or goes on with them: see [below](#pausing). `stop` and `start`, as qBittorrent 5 has them, do the same. |
| `POST /torrents/setCategory`, `/torrents/addTags` | Accepted and change nothing. |

Limits are saved as on the [Setup page](../web-interface/#setup). One that the configuration file sets, or any with `http.setup: view`, can't be changed, and answers `409`. Turning the alternative speeds on or off always works.

### Pausing

A paused torrent isn't saved to disk, and nothing of it is uploaded. What's written stays, and it goes on from there. Whatever plays or reads it in the mount still can, and downloads what it needs.

It's `pausedDL` while some of it is still to be saved, and otherwise `pausedUP` with its seeding limit not reached, so Radarr and Sonarr neither take it for failed nor remove it. It stays paused over a restart. `all` also pauses torrents added later, until they're resumed; resuming one of them leaves the others paused.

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

It answers at once and the files follow in the background, three torrents at a time (`save_at_once`):

- **While it runs** the torrent is `moving`, with `progress` and `amount_left` for what's written and `save_path` still in the mount. Then it's `uploading`, with `save_path` at the new folder. If it stops, it's `error`, and the dashboard and the log say why. Asking again goes on from there, as does a restart.
- **Streaming comes first.** Nothing is downloaded for it while someone playing is short of data, and one piece at a time while they aren't, or none with `streams_first`. It uses none of the cache, and the mount reads what's written from there.
- **Files left out** with `torrents/filePrio` aren't written. One chosen later is added.
- **A file gets its name** once it's complete and has been read back against the torrent's hashes. Until then it's a hidden `.part` file beside it. A file that's there already is never replaced. If it's just what the torrent holds, as when the torrent was deleted without its files, it's used as it is, and never deleted; otherwise the torrent stops with an error, and goes on by itself once the name is free.
- **Free space is checked first.** Without room for the torrent, those being saved beside it and 1 GiB to spare (`save_space_left`), nothing is written. If something else fills the disk meanwhile, it stops with 512 MiB left, keeps what's written, and goes on by itself once there's room.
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

- **A torrent is finished once it's all there.** Until then it's `downloading`, `stalledDL` with nobody to get it from, or `queuedDL` while it waits for others or for what's being played. Then it's `pausedUP` with its seeding limit reached, so Radarr and Sonarr import it, then remove it with its files.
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

## Health checks (Docker, Kubernetes)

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

## An example, from search to screen

1. **Radarr** looks for a film through the indexers that **Prowlarr** gives it, and picks a release.
2. Radarr sends the magnet link to **distribyted**, with the category `films`.
3. distribyted gets the list of files from peers, and shows the film in the `films` folder of the mount.
4. Radarr imports it, which makes a link in your library.
5. **Plex** finds the new file there.
6. When you press play, distribyted downloads what Plex reads and a little ahead of it. The rest is only downloaded if you go on watching.
