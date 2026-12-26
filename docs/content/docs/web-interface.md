---
title: Web interface
weight: 2
---

The web interface is at `http://localhost:4444` by default (`http.port` in the
[configuration](../configuration/)). Sign in with `http.user` and `http.pass`. It follows
your system's light or dark setting.

It has four places: **Dashboard**, **Library**, **Cache** and **System**. Library holds the
torrents, files and links, and System the log and the shared folders, with buttons under the
heading to move between them.

Each page opens with the answer to what you came to ask, in plain words. The rest, such as a
torrent's release name, magnet link, pieces and peers, is under **Details**, which stays open
once you open it.

A banner at the top of every page but the dashboard says when streaming is in trouble: a read
that has waited more than ten seconds for data, a file playing from a torrent nobody is
sharing, reads that gave up in the last hour, or links still waiting for their torrents a
couple of minutes after a start. Each has a link to where to look next.

## Dashboard

The dashboard opens with a sentence on what's playing, and names the first stream in trouble:
"Two streams playing, both well ahead", or "Sintel (2010) is waiting for data". A stream is
well ahead when at least the next minute, or all the rest of it, is in the cache.

Below it is each film or episode being streamed: where it's up to, and how much is ready ahead
of it. Its rail is like a player's: what has played, in the text colour, and what's cached
ahead, in cyan. When a stream has waited more than two seconds, or nobody is sharing its
torrent and little is cached ahead, it says why, with a button to look again for people
sharing it. **Details** has the release name, the speed it's read at and which parts of the
whole file are cached.

For a video or audio file (MKV, WebM, MP4, MOV, M4A, FLAC or MP3), distribyted reads how long
it plays from its header, once, and shows the position and what's ready as times; for anything
else, such as a book, a PDF or a ROM, they're in bytes. The position is estimated from how far
into the file the player reads, so it's approximate for a file whose bitrate varies.

**Needs you** shows only when something does, with one thing to do about each: a torrent
nobody is sharing, a link to a file that isn't there, or reads that gave up in the last hour.
Under it are how many torrents may pause as few people share them, how many links are waiting
for their torrents, and how full the cache is. The speeds over the last minute come last.

On a new server, with no torrents yet, it offers to add the first one. Without a route to
add it to, it says how to make one in the configuration file, as the Library does.

Colours keep one meaning across the interface: indigo for what you can press or follow,
cyan for cached data, and green, amber and red for health. Paused and connecting are grey,
as they need nothing from you.

{{< screenshot name="dashboard" alt="The dashboard" >}}

## Library

### Torrents

Torrents are listed by route, each a folder of torrents in every mount. A torrent goes by
the name your links file it under, such as "Sintel (2010)". One with no links, or whose links
are filed under different names, keeps its release name. Each row says how the torrent is, and
its speed while it's moving. **Add torrent** adds one from a magnet link, once there is a route.

**Needs you**, at the top, lists up to three torrents nobody is sharing, the newest first, and
links to the rest. Only what's cached of them will play. **Look again** tries the peers a
torrent had before and searches the DHT, rather than waiting for its next announce. It can take
a minute, and a private torrent only gets the first.

The search box above the list keeps the torrents whose title or release name has every word
typed, and the menu beside it orders them by name, by how much they're moving, with those
needing attention first, or newest first. Both are part of the page's address, so a reload or
a bookmark keeps them.

A torrent's name opens its own page: how it is, then its files and whether each is ready to
play. One that would start but can't finish, as nobody is sharing the rest, says so. The
buttons under them get every file ready by downloading its start and end, clear the torrent
from the cache, or delete it.

Its **Details** have the release name, magnet link, how many of its pieces are here, and the
links that show each file, so you can see what a library would lose before deleting it. They
also list each connected peer's address, client, how it was found, how much of the torrent it
has, and its speeds, seeders first.

{{< screenshot name="routes" alt="The Library's torrents, with two that need you" >}}

A magnet link that can't be added says why, without closing the dialog.

{{< screenshot name="add-magnet" alt="Adding a magnet link that isn't valid" >}}

### Files

Everything the mounts show. A torrent's folder or file goes by its name in your library, with
its own name under it. Download a file, make a folder, rename or delete what you
added, or link a file to a second path. Files inside a torrent are managed from Torrents.

Each torrent's file says whether it's **Ready to play**: its start and end, which a player
reads before it shows a frame, are in the piece cache. Select that to see how much of the
file is cached and how many peers its torrent has, and to download its start and end, or
the whole file, ahead of time. A file over half the piece cache (`global_cache_size`)
can't be downloaded whole, as it would push everything else out.

A file linked into a library, as Radarr's and Sonarr's imports do, has its start and end
downloaded straight away, so its first play starts at once.

When an episode that's been played is 95% through, the next one, the next file in the
folder it's linked into (or in its torrent's own folder, for a season pack), has its first
five minutes and its end downloaded, so it starts at once and plays while the rest arrives.
Five minutes is worked out from the playing episode's size and duration, from 64 MB to
1 GB; without a duration it's 5% of the file, up to 512 MB. Played means read on from
where it was for at least 30% of the file, and, when its duration is known, no faster than
twice real time: a library app reading the last minutes for the credits, or reading the
whole file at full speed, doesn't get the next episode downloaded.

{{< screenshot name="files" alt="The Library's files" >}}

### Links

A link shows a file at a second path, such as a film filed the way your library names it.
In **Add link**, type part of a file's name or folder to search the mount, and pick the
file from the matches; every word typed has to appear in its path. Archives are found as
files, not searched inside.

Links, and the folders and files made in the mount, come back after a restart. A link
whose torrent is still loading appears in the mounts as soon as the torrent does.

A link goes by its name, with its folder under it; select it to see the file it shows.

Until its torrent loads, a link is marked as waiting for it; one whose path isn't in the mount
and isn't waiting for anything is marked as missing. The line above the list counts both, and
**Needs attention** in the menu beside the search box shows only those links.

{{< screenshot name="links" alt="The Library's links" >}}

## Cache

How full the piece cache (`global_cache_size`) is, then what's using it, torrent by torrent,
under the same names as the Library, with when each was last read. The pieces read longest ago
are evicted first as the cache fills, so there's nothing to do when it's full, but a film that
played yesterday may need downloading again today. **Clear** removes a torrent's pieces now;
they download again when it's next played.

By default a tenth of the cache (`protected_cache_percent`) is kept for the start and end of
every file large enough to play, which only other files' starts can evict, so a film played
through doesn't make everything else wait for peers again. **Details**
says how much of that share is in use, and how much of the cache each torrent has.

**What was downloaded, and why** says what was downloaded in the last day and since distribyted started, and
why: read by a player or another app through the mount, linked into a library, got ready as
the next episode, or prepared by hand. A row notes how much of it was downloaded a second
time because the cache had evicted it; much of that means the cache is too small. Under it,
how long the latest files opened waited for their first byte.

## System

### Log

The newest entries first, filtered by level, with errors and warnings standing out. New entries appear as they're written. The
search box keeps the entries holding every word typed, in their message or fields, such as
a film's name, a path or a torrent's hash.

{{< screenshot name="logs" alt="The log" >}}

### Shared folders

Local folders shared as torrents, each with a magnet link that follows the folder's
contents. They're set in the `servers` section of the [configuration](../configuration/).

{{< screenshot name="servers" alt="The shared folders" >}}

## On a phone

Below 900 pixels wide the sidebar becomes a bar along the bottom with the same four places.
Log out is at the top right.

{{< screenshot name="mobile" alt="The dashboard and the Library on a phone" >}}
