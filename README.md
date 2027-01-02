<br />
<div align="center">
  <a href="https://apollogeddon.github.io/distribyted/">
    <img src="docs/static/images/logo.svg" alt="distribyted logo" width="96">
  </a>

  <h3 align="center">distribyted</h3>

  <p align="center">
    Open a torrent like any other file.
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

distribyted is a torrent client that shows torrents as files. You can open them straight away, and it downloads only the parts that are read, so terabytes fit in a small cache.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/static/images/screenshots/dashboard-dark.png">
  <img alt="The distribyted dashboard: whether it's working, what's playing, what needs a look, cache use and speed" src="docs/static/images/screenshots/dashboard-light.png">
</picture>

## What it does

- **Plays straight away.** Watch a film in Plex or VLC without waiting for the download.
- **Mounts anywhere.** Use it as a folder on Linux, macOS and Windows, or over WebDAV or HTTP.
- **Works with Radarr and Sonarr.** They add and remove torrents as they would in qBittorrent.
- **Opens archives.** Look inside `.zip`, `.rar` and `.7z` files without extracting them yourself, even when they're split into parts.
- **Saves what you want to keep.** Stream a torrent, or download it to disk for good.
- **Slows down when you want.** Limit its speed, at set hours too, or pause it, from the Setup page.
- **Shares folders.** Turn a local folder into a torrent, with a magnet link that stays up to date.

## Quick start

1. To see torrents as a folder, install a FUSE driver: `fuse` or `libfuse2` on Linux (`libfuse2t64` on newer Debian and Ubuntu), [WinFsp](https://github.com/winfsp/winfsp) on Windows or [macFUSE](https://osxfuse.github.io/) on macOS. WebDAV, HTTP and the web interface don't need one.
2. Download distribyted from the [releases page](https://github.com/Apollogeddon/distribyted/releases), or [run it with Docker](https://apollogeddon.github.io/distribyted/docs/#with-docker).
3. Start it:

   ```bash
   ./distribyted --config my-config.yaml
   ```

   If the file doesn't exist, distribyted writes one, with the user `admin` and a random password.

4. Open `http://localhost:4444` and sign in. Your files are in `./distribyted-data/mount`.

   On Linux, unless you run it as root, add `user_allow_other` to `/etc/fuse.conf` first, or set `fuse.allow_other: false` in the configuration file. Otherwise the folder stays empty.

Next, [connect Radarr and Sonarr](https://apollogeddon.github.io/distribyted/docs/integration/), or see [every setting](https://apollogeddon.github.io/distribyted/docs/configuration/).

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
