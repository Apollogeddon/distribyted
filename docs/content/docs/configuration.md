---
title: Configuration
description: Every setting in the configuration file, with its default.
weight: 4
---

distribyted reads a YAML configuration file, by default `./distribyted-data/config/config.yaml`.

What this file sets always wins. The [Setup page](../web-interface/#setup) can change most of the rest, and saves that in `settings.yaml` in the metadata folder. To have everything come from this file, set `http.setup` to `view`:

```yaml
http:
  setup: view
torrent:
  slower_download_limit: 5120 # 5 MB/s
  slower_upload_limit: 256
  slower_hours: "18:00-23:00"
```

## Global settings

### `http`
Configures the web dashboard and management API.

| Field | Description | Default |
| :--- | :--- | :--- |
| `port` | The port for the HTTP server. The `--http-port` flag or `DISTRIBYTED_HTTP_PORT` overrides it. | `4444` |
| `ip` | The IP address to bind to. `127.0.0.1` serves this machine only; `0.0.0.0` serves every address, so use it only on a network you trust or behind a proxy with TLS, as logins travel in plain HTTP. The `--http-ip` flag or `DISTRIBYTED_HTTP_IP` overrides it. | `127.0.0.1` (the container image sets `0.0.0.0`) |
| `httpfs` | Serves the files over HTTP at `/fs`. **Files** in the web interface needs it to download. | `false`, but `true` in the generated configuration |
| `user` | Username for the native API and qBittorrent-compatible API. Required unless `disable_auth` is `true`. | `admin` in the generated configuration |
| `pass` | Password for the web interface, native API and qBittorrent-compatible API. Required unless `disable_auth` is `true`: an empty one is rejected at startup. | A random one, written to the generated configuration on first run |
| `disable_auth` | Set to `true` to run the HTTP interface with no authentication at all. | `false` |
| `setup` | `change` lets the [Setup page](../web-interface/#setup), and apps through the qBittorrent-compatible API, change the settings that this file doesn't set. `view` has them show every setting and change none, and ignores what was changed before, so that this file is all there is. | `change` |
| `pprof` | Expose `net/http/pprof` under `/debug/pprof`, behind the same session auth as the dashboard. Diagnostic tool — leave off unless actively investigating goroutine/memory growth (see `read_timeout` below). | `false` |

{{< callout type="warning" >}}
**Addresses and logins:** a configuration that names `ip: "0.0.0.0"` for `http` or `webdav` listens on every address, and distribyted logs a warning at startup for each. Change it to `127.0.0.1` unless other machines need it. A login left as `admin`/`admin` is only warned about at startup too, not refused: change `http.pass` and `webdav.pass`.
{{< /callout >}}

To keep a login out of the file, set `DISTRIBYTED_HTTP_USER` and `DISTRIBYTED_HTTP_PASS`, or `DISTRIBYTED_WEBDAV_USER` and `DISTRIBYTED_WEBDAV_PASS`, in the environment. They override the file, but don't turn on a login that `disable_auth` turns off, or WebDAV without a `webdav` section.

A file you open under `/fs` runs no scripts, as a torrent can have a web page in it that would otherwise act as you.

### `webdav`
Configures the WebDAV server for remote filesystem access. Without this section, WebDAV is off.

| Field | Description | Default |
| :--- | :--- | :--- |
| `port` | The port for the WebDAV server. The `--webdav-port` flag or `DISTRIBYTED_WEBDAV_PORT` overrides it. | `36911` |
| `ip` | The IP address to bind to. Basic auth travels in plain HTTP, so keep `127.0.0.1` unless other machines need WebDAV. The `--webdav-ip` flag or `DISTRIBYTED_WEBDAV_IP` overrides it. After 5 failed logins from one address, it waits before trying again, longer after each further failure. | `127.0.0.1` (the container image sets `0.0.0.0`) |
| `user` | Username for authentication. Required. | `admin` in the generated configuration |
| `pass` | Password for authentication. Required: an empty one is rejected at startup. | A random one (the same as `http.pass`), written to the generated configuration on first run |

### `fuse`
Configures the FUSE mount settings. Without this section, nothing is mounted.

| Field | Description | Default |
| :--- | :--- | :--- |
| `path` | Local directory where the filesystem will be mounted. On Windows, use a folder that doesn't exist yet, or a drive letter such as `X:`. | `./distribyted-data/mount` |
| `allow_other` | Allow other users to access the mount point. Needs `user_allow_other` in `/etc/fuse.conf`. The `--fuse-allow-other` flag or `DISTRIBYTED_FUSE_ALLOW_OTHER` turns it on too. | `false`, but `true` in the generated configuration |

### `torrent`
Core settings for the BitTorrent engine.

| Field | Description | Default |
| :--- | :--- | :--- |
| `global_cache_size` | Maximum size of the piece cache in MB, on every platform; the pieces read longest ago are evicted past it. Pieces still downloading are kept apart, in `cache-partial`, and don't count: evicting one before it finished made it fail its hash check, and the peer that sent it was banned. `-1` means no limit. A cache already larger than this is trimmed to this size on start. | `2048` (2GB) |
| `archive_extract_limit` | Largest file inside a `.zip`, `.rar` or `.7z`, in MB, that can be read. One that's compressed is extracted to a temporary file as it's read, so this bounds the disk one archive entry can use. Reading a bigger one fails (`EFBIG` through FUSE). `-1` means no limit. | `4096` (4GB) |
| `metadata_folder` | Path to store metadata, databases, and cache. The torrent database (`magnetdb`) keeps each torrent's magnet, its metadata (file list and piece hashes), so a restart lists its files without waiting for peers, and the addresses of up to 20 peers that sent it data, which it tries first when it next needs data. It sits outside the cache: `global_cache_size` doesn't count it and cache eviction never removes it. A torrent's metadata and peers are deleted when the torrent is removed, and on startup for any torrent no longer in the configuration, a torrent folder or the database. | `./distribyted-data/metadata` |
| `read_timeout` | Seconds a filesystem read may go without making forward progress before it's abandoned and fails. Resets on progress rather than being a total time budget, so a legitimately slow read on a thin swarm can still take longer than this in total — it only bounds *stalls*. Any read that blows this deadline is guaranteed to return within it rather than hang the mount, even if the underlying torrent library never would on its own. | `120` |
| `add_timeout` | Timeout in seconds when adding a new torrent (metadata fetch). | `60` |
| `continue_when_add_timeout` | If true, a new torrent whose metadata hasn't come within `add_timeout` is kept, and goes on waiting for it. If false, adding it fails. A torrent added before always goes on waiting after a restart, listed as `metaDL`, so that the app that added it can remove it. | `false`, but `true` in the generated configuration |
| `disable_ipv6` | Disable IPv6 support in the torrent engine. | `false` |
| `disable_tcp` | Disable TCP protocol. | `false` |
| `disable_utp` | Disable uTP protocol. | `false` |
| `disable_dht` | Disable the DHT, so peers are found only through trackers and peer exchange. | `false` |
| `disable_upnp` | Don't ask the router to forward the listening port (UPnP and NAT-PMP). | `false` |
| `listen_port` | Port the torrent engine listens on for peers, over TCP and uTP. `-1` picks a random free port. | `42069` |
| `seed` | Keep uploading a torrent to other peers once it's complete, which `servers` need to share their folders. With it off, `servers` still make magnets, but their content isn't shared with the swarm. | `false` |
| `download_limit` | The fastest distribyted downloads, in KB a second, for everything together: what's played, what's saved and peers' messages. Below what a film needs, it stops and starts. `0` is no limit. | `0` |
| `upload_limit` | The same for uploads. Even with `seed` off, distribyted uploads to peers it's downloading from. | `0` |
| `slower_download_limit`, `slower_upload_limit` | Limits to switch to, in KB a second: during `slower_hours`, with **Slower** on the Setup page, or from an app, as qBittorrent's alternative speeds. `0` leaves that one as it usually is. | `0` |
| `slower_hours` | When to switch to the slower limits every day, such as `"22:00-07:00"`. Switched by hand, it stays so until they next begin or end. They go by the time zone in the `TZ` variable, such as `TZ=Europe/London`, which is UTC in a container that doesn't set it. | (None) |
| `ip` | Public IP to report to trackers/DHT. | (Auto-detected) |
| `max_conns_per_torrent` | Maximum peer connections per torrent, and how many it may be dialling at once. distribyted defaults to half the torrent library's 50 established, and the library's own 25 dialling: in a swarm with many dead addresses each dial waits out its timeout, so fewer at once is slower to reach the seeders. Raise it on a fast connection if a torrent has many available peers. | `25` |
| `protected_cache_percent` | Share of `global_cache_size` kept for the first 32 MB and last 8 MB of every file of 64 MB or more: what a player reads before it shows a frame. Only other files' starts compete for this share, so one film played through, or a library app reading every file, can't push the starts out, and everything else still opens at once. Kept in `cache-protected`, beside `cache`. `-1` turns it off; a start already cached moves between the two either way, without downloading it again. Raise it for a large library played a little of many files at a time. | `10` |
| `probe_readahead` | Download nothing past the piece a read is in until a handle has read 8 MB in order, as a player does, then what a file being played gets. A library app or `ffprobe` reading a file's header, its end and a few frames through it then costs only the pieces it reads: 40% less in the benchmark, with no change to how fast playback starts or streams (see [Benchmarking](../benchmarking/)). | `false` |
| `save_folders` | Folders that torrents may be [saved to for good](../integration/#saving-a-torrent-to-disk) with `torrents/setLocation`, along with any folder beneath them. Each is an absolute path that must exist already, so that a disk that isn't mounted isn't written to by mistake. With none, every request is refused. The mount and `metadata_folder` are never allowed. | (None) |
| `save_at_once` | How many torrents are saved to disk at a time. The others wait for their turn. | `3` |
| `save_space_left` | Space to leave free on the disk torrents are saved to, in MB. Saving doesn't start without room for it, and one that's running stops once it has used 512 MB of that, or half of it when that's less. `-1` leaves none. | `1024` |
| `streams_first` | Save nothing at all while anything is played, and until 30 seconds after. With it off, saving waits while what's played is short of data, and otherwise goes on a piece at a time. | `false` |
| `responsive_reads` | Return reads as soon as their data has arrived, instead of waiting for the whole covering piece to finish downloading *and* pass hash verification. Substantially reduces time-to-first-byte, especially with large piece lengths (see [Benchmarking](../benchmarking/)) — but bytes may reach a reader before their integrity against the torrent's hash has been confirmed. | `false` |

### `log`
Configures application logging.

| Field | Description | Default |
| :--- | :--- | :--- |
| `debug` | Enable verbose debug logging. | `false` |
| `path` | Directory where log files will be saved. | (None: no log file) |
| `max_size` | Maximum size of each log file in MB. `0` means 100. | `50` |
| `max_backups` | Number of old log files to keep. Older ones are deleted when distribyted starts and whenever a file is full. `0` keeps them all. | `2` |
| `max_age` | Number of days to keep old log files. `0` keeps them whatever their age. | `0` |

Up to version 1.5.0, a `log` section that left out `max_backups` kept every old log file. It now keeps 2, so the first start after updating deletes the rest: set `max_backups: 0` before updating to keep them.

When a stream's reads keep failing, the torrent engine's "read failed" messages are logged at once the first time, then at most once a minute for each torrent and error, with how many were left out in `left_out`.

---

## Data sources

### `routes`
Routes allow you to organize torrents into virtual folders.

```yaml
routes:
  - name: "Movies"
    torrents:
      - magnet_uri: "magnet:?xt=urn:btih:..."
      - torrent_path: "./torrents/example.torrent"
  - name: "Linux ISOs"
    torrent_folder: "/path/to/folder/with/torrents"
```

| Field | Description |
| :--- | :--- |
| `name` | The name of the virtual folder in the filesystem. |
| `torrents` | A list of specific torrents, each a `magnet_uri` or a `torrent_path` to a local `.torrent` file. |
| `torrent_folder` | A local folder whose `.torrent` files, and `.magnet` files holding a magnet link, are added when distribyted starts, with those in its subfolders. Restart it after adding one. |
| `previous_names` | Names the route had before. At each start, the torrents added to them, and the links, folders and files made in them or showing a file in them, move to this route. |
| `save_folder` | Saves every torrent that's added to the route from then on in this folder, as an [ordinary download](../integration/#saving-everything-in-a-category). It has to be one of `torrent.save_folders`, or in one. Without it, the route streams. |
| `archives` | How a `.zip`, `.rar` or `.7z` in the route shows, here and wherever it's linked: as a folder of what's in it (`folders`), or as the file it is (`files`), for an emulator or an app that opens archives itself. The default is `folders`. |

To rename a route, change its `name` and list the old one in `previous_names`:

```yaml
routes:
  - name: "radarr"
    previous_names: ["torrents-movies"]
```

Without it, the torrents added to the old route stay under it, and it comes back beside the
new one. Change the category in Radarr or Sonarr at the same time, once nothing is downloading:
they find a download by its category, and lose track of one still under the old name. Leave
`previous_names` in place for as long as you like; once everything has moved, it does nothing.

### `servers`
Servers turn a local folder into a live torrent. Others can only download it with `torrent.seed: true`, or once **Upload** is on in the [Setup page](../web-interface/#setup) and distribyted has restarted.

```yaml
torrent:
  seed: true

servers:
  - name: "My Shared Folder"
    path: "/home/user/share"
    trackers:
      - "udp://tracker.opentrackr.org:1337/announce"
```

| Field | Description | Default |
| :--- | :--- | :--- |
| `name` | Name of the server. | |
| `path` | Local folder to monitor and share. | |
| `trackers` | List of tracker URLs to announce to. | |
| `watcher_interval` | Seconds between checks of the folder for changes; a change makes a new magnet. | `5` |
