---
title: Getting started
description: Run distribyted with Docker or from a binary, and open torrents as files.
weight: 1
---

distribyted is a torrent client that presents torrents as files. When an application
reads a file, distribyted fetches only the pieces that read covers, and keeps them in a
local cache.

{{< screenshot name="dashboard" alt="The distribyted dashboard: whether it's working, what's playing, what needs a look, cache use and speed" >}}

The [web interface](web-interface/) shows what's happening and lets you manage torrents,
files and links.

## How it works

1. The virtual filesystem works out which pieces of the torrent a read needs.
2. The torrent engine asks the swarm for only those pieces.
3. The data goes straight to the application that asked for it.

## What you need

To see torrents as a folder, distribyted needs a FUSE driver:

- **Linux:** FUSE 2, which is the `fuse` package, or `libfuse2` beside `fuse3` (`libfuse2t64` on newer Debian and Ubuntu). The container image has it already.
- **Windows:** [WinFsp](https://github.com/winfsp/winfsp).
- **macOS:** [macFUSE](https://osxfuse.github.io/).

WebDAV, HTTP and the web interface need nothing extra.

## Run it

### With Docker

Needs a Linux host, as the files are shown through FUSE. Make a folder that the image's user can write to, then start it:

```bash
mkdir -p data && sudo chown 100:101 data
```

```bash
docker run -d --name distribyted \
  --device /dev/fuse --cap-add SYS_ADMIN \
  -p 4444:4444 -v ./data:/distribyted-data:rshared \
  ghcr.io/apollogeddon/distribyted:latest
```

The configuration file is then `data/config/config.yaml`, and your files are in `data/mount`. Only the
container's user can read the configuration file, so get the password with `sudo grep pass data/config/config.yaml`. If
`data/mount` stays empty:

- **AppArmor blocks the mount** on Debian and Ubuntu. Add `--security-opt apparmor=unconfined`.
- **`:rshared` is what shows the files outside the container.** Give it to every other container that reads them too, such as Plex, or use `:rslave` there.

For WebDAV, publish port `36911` as well.

### From a binary

Download it from the [releases page](https://github.com/Apollogeddon/distribyted/releases), then start it with a
configuration file:

```bash
./distribyted --config my-config.yaml
```

If the file doesn't exist, distribyted writes one from its built-in template. Without
`--config` it uses `./distribyted-data/config/config.yaml`. `examples/conf_example.yaml` in the
repository is that template with the passwords left for you to set. See
[Configuration](configuration/) for every setting.

On Linux, unless you run it as root, add `user_allow_other` to `/etc/fuse.conf` first, or set `fuse.allow_other: false` in the configuration file. Otherwise the folder stays empty.

{{< callout type="warning" >}}
The generated configuration logs in as `admin`, with a random password written to the file on
first run (the same one for the web interface and WebDAV). Read it from `http.pass` and `webdav.pass`.
{{< /callout >}}

## Reach your files

| Interface | Default address |
| --- | --- |
| FUSE | `./distribyted-data/mount` |
| WebDAV | `http://localhost:36911` |
| Web interface | `http://localhost:4444` |

Both listen on `127.0.0.1` only, unless `http.ip` and `webdav.ip` say otherwise (see [Configuration](configuration/)).

To let Radarr or Sonarr add torrents, see [Integration](integration/).
