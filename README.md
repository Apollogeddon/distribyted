<br />
<div align="center">
  <a href="https://apollogeddon.github.io/distribyted/">
    <img src="docs/static/images/logo.svg" alt="distribyted logo" width="96">
  </a>

  <h3 align="center">distribyted</h3>

  <p align="center">
    Torrent client with on-demand file downloading as a virtual filesystem
    <br />
    <a href="https://apollogeddon.github.io/distribyted/docs/"><strong>Read the docs</strong></a>
    <br />
    <br />
    <a href="https://apollogeddon.github.io/distribyted/docs/configuration/">Configuration</a>
    &middot;
    <a href="https://apollogeddon.github.io/distribyted/docs/integration/">Integration</a>
    &middot;
    <a href="https://apollogeddon.github.io/distribyted/docs/development/">Development</a>
  </p>
</div>

<br />

## Overview

distribyted gives you access to terabytes of data instantly using minimal local disk space. It adds torrents as files you can open straight away, and downloads only the parts that are read.

- **Multimedia:** Stream 4K movies directly in VLC or Plex without waiting for the full download.
- **Datasets:** Browse massive public datasets and only download the specific files or offsets needed for analysis.
- **Gaming:** Access large ROM collections or game backups directly from the filesystem.
- **Content Sharing:** Use the **Server** feature to instantly share a local folder with anyone via a magnet link.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/static/images/screenshots/dashboard-dark.png">
  <img alt="The distribyted dashboard: whether it's working, what's playing, what needs a look, cache use and speed" src="docs/static/images/screenshots/dashboard-light.png">
</picture>

<details>
<summary>More of the web interface</summary>

<table>
<tr><th>Library</th><th>Files</th></tr>
<tr><td><picture><source media="(prefers-color-scheme: dark)" srcset="docs/static/images/screenshots/routes-dark.png"><img alt="Library: torrents by the names your links give them, with those that need you first" src="docs/static/images/screenshots/routes-light.png"></picture></td><td><picture><source media="(prefers-color-scheme: dark)" srcset="docs/static/images/screenshots/files-dark.png"><img alt="Files: browsing the mounted folders, with download, link, rename and delete" src="docs/static/images/screenshots/files-light.png"></picture></td></tr>
<tr><th>Links</th><th>Log</th></tr>
<tr><td><picture><source media="(prefers-color-scheme: dark)" srcset="docs/static/images/screenshots/links-dark.png"><img alt="Links: a file shown at a second path" src="docs/static/images/screenshots/links-light.png"></picture></td><td><picture><source media="(prefers-color-scheme: dark)" srcset="docs/static/images/screenshots/logs-dark.png"><img alt="Log: newest first, filtered by level" src="docs/static/images/screenshots/logs-light.png"></picture></td></tr>
<tr><th>Shared folders</th><th>On a phone</th></tr>
<tr><td><picture><source media="(prefers-color-scheme: dark)" srcset="docs/static/images/screenshots/servers-dark.png"><img alt="Shared folders: a local folder shared as a torrent with its magnet link" src="docs/static/images/screenshots/servers-light.png"></picture></td><td><picture><source media="(prefers-color-scheme: dark)" srcset="docs/static/images/screenshots/mobile-dark.png"><img alt="The dashboard and the Library on a phone" src="docs/static/images/screenshots/mobile-light.png"></picture></td></tr>
</table>

</details>

## Features

- **Filesystem Access:** Mount torrents via **FUSE** (Linux, macOS and Windows), **WebDAV**, or **HTTP**.
- **On-Demand Downloading:** Only downloads the specific blocks of data being read.
- **Expandable Archives:** Automatically mount and seek through `.zip`, `.rar`, and `.7z` archives inside torrents.
- **Routes:** Organize different sets of torrents into virtual folders.
- **Servers:** Turn any local folder into a live torrent with automatic magnet link updates.
- **qBitTorrent API Compatibility:** Drop-in integration with **Radarr**, **Sonarr**, and **Prowlarr**.

## How it Works

Distribyted acts as a bridge between the BitTorrent swarm and your operating system. When a file is accessed:

1. The **Virtual Filesystem (VFS)** identifies which blocks of the torrent are needed.
2. The **Torrent Engine** requests only those specific pieces from the swarm.
3. Data is streamed directly to the requesting application, using a local cache for performance.

## Requirements

Mounting torrents as a folder needs a FUSE driver:

- **Linux**: FUSE (the `fuse` or `fuse3` package).
- **Windows**: [WinFsp](https://github.com/winfsp/winfsp).
- **macOS**: [macFUSE](https://osxfuse.github.io/).

WebDAV, HTTP and the web interface need nothing extra.

## Installation

Download a binary for Linux, macOS or Windows from the [releases page](https://github.com/Apollogeddon/distribyted/releases), or run the container image `ghcr.io/apollogeddon/distribyted`.

## Quick start

### 1. Configuration

The application uses a YAML configuration file. On first run, distribyted writes one to `./distribyted-data/config/config.yaml` with a random password, or to the path you give it. [`examples/conf_example.yaml`](examples/conf_example.yaml) is the same file with the passwords left for you to set: distribyted won't start until they are.

### 2. Running

```bash
./distribyted --config my-config.yaml
```

The path can also be the one argument (`./distribyted my-config.yaml`); anything else on the command line after the flags is refused.

### 3. Accessing Files

- **FUSE:** Mounted to `./distribyted-data/mount` (default).
- **WebDAV:** `http://localhost:36911` (user `admin`, with a random password written to the generated config on first run).
- **Web UI:** `http://localhost:4444`

Both listen on `127.0.0.1` only, unless `http.ip` and `webdav.ip` (or `--http-ip` and `--webdav-ip`) say otherwise; the container image listens on every address, reached through the ports you publish.

---

## Integrations

### Radarr / Sonarr

Add `distribyted` as a **qBitTorrent** download client:

- **Host:** `localhost` | **Port:** `4444`
- **Category:** Use the name of one of your configured **Routes**.

### Supported qBitTorrent API (v2) Endpoints

- `POST /auth/login` (Session-cookie auth against `http.user`/`http.pass`) and `POST /auth/logout`
- `GET /torrents/info` (Compatible listing) and `GET /sync/maindata`
- `POST /torrents/add` (Adds magnets and `.torrent` files to routes)
- `POST /torrents/delete` (Surgical removal)
- `GET /torrents/files` and `POST /torrents/filePrio` (A torrent's files, and which of them its folder lists)
- `GET /torrents/categories`, `POST /torrents/createCategory` and `POST /torrents/removeCategories` (Routes and categories)
- `/app/*` and `/transfer/*` (Version, preferences and transfer info)

The native API under `/api` and every route are listed in [Integration](https://apollogeddon.github.io/distribyted/docs/integration/#http-api).

### Health checks

`GET /healthz` (the HTTP server is up) and `GET /readyz` (torrents and routes loaded, and the FUSE filesystem mounted when configured) answer `200 ok` without a login, and say nothing else. `distribyted healthcheck` checks them from inside the container, which the image uses as its `HEALTHCHECK`. See [Integration](https://apollogeddon.github.io/distribyted/docs/integration/#health-checks-docker-kubernetes).

## Documentation

The full guides are on the [documentation site](https://apollogeddon.github.io/distribyted/docs/) (source in [`docs/`](./docs/)):

- **[Workflows](https://apollogeddon.github.io/distribyted/docs/workflows/)**: Visual guides on system interactions and data flow.
- **[Configuration](https://apollogeddon.github.io/distribyted/docs/configuration/)**: Detailed YAML configuration guide.
- **[Integration](https://apollogeddon.github.io/distribyted/docs/integration/)**: Setup with Radarr, Sonarr, and Plex.
- **[Architecture](https://apollogeddon.github.io/distribyted/docs/architecture/)**: Learn how the internal VFS and Torrent engine work.
- **[Development](https://apollogeddon.github.io/distribyted/docs/development/)**: Guide for building from source and contributing.

## Contributing

Contributions are welcome! Please check the [Development Guide](https://apollogeddon.github.io/distribyted/docs/development/) to get started.

## About this fork

This is a fork of [distribyted/distribyted](https://github.com/distribyted/distribyted), created by Antonio Navarro Pérez and its contributors. It has been modified since April 2026, among other things with:
- security fixes
- a reworked torrent service and filesystem
- a server-rendered web interface
- a new build and release pipeline

The [commit history](https://github.com/Apollogeddon/distribyted/commits/main) and [CHANGELOG](./CHANGELOG.md) record every change.

## License

Distributed under the GNU General Public License, version 3, the same as the original project. See [`LICENSE`](./LICENSE) for the full text.

Third-party code and assets bundled in `web/assets` keep their own licenses, given in their file headers or in a `LICENSE` file beside them.
