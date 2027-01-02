---
title: Web interface
description: What the pages of the web interface show, and what you can do on each.
weight: 2
---

The web interface is at `http://localhost:4444` by default (`http.port` in the
[configuration](../configuration/)). Sign in with `http.pass`; you stay signed in for 24 hours after you last used it. It follows
your system's light or dark setting.

It has five places: **Dashboard**, **Library**, **Cache**, **Setup** and **Activity**. Library holds the
torrents, files and links, and any folders you share, with buttons under the heading to move
between them.

A banner at the top of every page but the dashboard, which says the same itself, says when streaming is in trouble: a read that has waited
more than ten seconds for data, a file playing from a torrent with no peers left, reads
that gave up in the last hour, or links still waiting for their torrents a couple of minutes
after a start. Each has a link to where to look next.

## Dashboard

The dashboard opens with one line that says whether distribyted is working. When something is
wrong it names it, counts anything else that needs a look, and links to where to go. It tells
apart what stops things, such as a mount that isn't there or a stream waiting for data, from
what leaves the rest working, such as a torrent with no peers. After a start it says how many
torrents have loaded.

Under that is what's playing. Beside it on a wide screen, and below it on a phone, **Needs you**
lists the torrents with no peers, torrents that didn't load, links whose file is missing or
that still wait for their torrent, and reads that gave up in the last hour, each with a button
for what to do about it. It isn't there when nothing is. When no torrent at all has a peer, the
line at the top says so once instead.

While a torrent is being [saved to disk](../integration/#saving-a-torrent-to-disk), its name
is next with a bar and how far it is. It's marked as saved for a day once it's done, and one that
stopped says why. **Waiting at 40%** means that it stands still while something plays, and goes on by itself. The torrent's own page has where it goes and how much is written, and buttons to try
again or stop.

Then come three figures, each opening the page with the detail:

- **Torrents:** how many there are and what they hold in all, and how many are still loading. A
  torrent's size counts once its metadata has come.
- **Cache:** how full the piece cache is.
- **Downloaded:** how much was downloaded in the last day, or since distribyted started if
  that's sooner, and how much of it had been downloaded before, then evicted.

Last are the speeds now with a chart of the last minute, and the four torrents added last. When
a torrent was added is recorded since version 1.8.0: older ones, and those from the
configuration file or a torrent folder, have no time and aren't listed. The Library's *Newest*
order uses the same times.

The page refreshes every two seconds while it's in view. The links are checked every 30 seconds,
and each time the page is opened.

On a new server, with no torrents yet, it offers to add the first one. Without a route to
add it to, it says how to make one in the configuration file, as the Library does.

**Now playing** lists the files being read, as a player streams them. Each has a rail like
a player's: what has played, in the text colour; what's cached ahead of it, in blue; and,
under it, which parts of the whole file are cached. For a video or audio file (MKV, WebM,
MP4, MOV, M4A, AVI, TS, WMV, FLAC, MP3, OGG, Opus or WAV), distribyted reads how long it plays from its header, once, and
shows the position and what's buffered as times; for anything else, such as a book, a PDF
or a ROM, they're in bytes. The position is estimated from how far into the file the player
reads, so it's approximate for a file whose bitrate varies. A stream whose read has waited
more than two seconds, or whose torrent has no peers left with little cached ahead, says so.

Colours keep one meaning across the interface: blue for what you can press or follow
and for cached data, and green, amber and red for health. Paused and
connecting are grey, as they need nothing from you.

{{< screenshot name="dashboard" alt="The dashboard" >}}

## Library

### Torrents

Torrents are listed by route, each a folder of torrents in every mount. A torrent goes by
the name your links file it under, such as "Sintel (2010)". One with no links, or whose links
are filed under different names, keeps its release name. Each shows its health, which of its
pieces are here and what share that is, its download speed and its peers, and on a wide
screen its release name. **Add magnet** adds a torrent to a route, once there is one.

**Needs you**, at the top, lists up to three torrents with no peers, the newest first, and
links to the rest. Only what's cached of them will play. **Look for peers** tries the peers a
torrent had before and searches the DHT, rather than waiting for its next announce. It can take
a minute, and a private torrent only gets the first.

The search box above the list keeps the torrents whose title or release name has every word
typed, and the menu beside it orders them by name, by how much they're moving, with those
that need you first, or newest first. Both are part of the page's address, so a reload or
a bookmark keeps them.

Selecting a torrent opens its own page: how much of it is cached, its speeds and peers, and
its files, with whether each is ready to play and what it's linked as. A file of a torrent with
no peers left can start and then stop, and says so. Buttons download the start and end of every
file, free its cache, or delete it, and look for peers when it has none.

Each file has the paths of the links that show it, so you can see what a library would lose
before deleting the torrent. One from the configuration file or a torrent folder can't be
deleted here: take it out of there, then restart distribyted. **Copy magnet** copies its magnet
link, and the peers at the end open to each one's address, client, how it was found, how much
of the torrent it has, and its speeds, seeders first.

{{< screenshot name="routes" alt="The Library's torrents, with two that need you" >}}

A magnet link that can't be added says why, without closing the dialog.

{{< screenshot name="add-magnet" alt="Adding a magnet link that isn't valid" >}}

### Files

Everything the mounts show. Download a file, make a folder, rename or delete what you
added, or link a file to a second path. Files inside a torrent are managed from Torrents.

Each torrent's file says whether it's **Ready to play**: its start and end, which a player
reads before it shows a frame, are in the piece cache. Select it to see how much of the
file is cached and how many peers its torrent has, and to download its start and end, or
all of it, ahead of time. A file over half the piece cache (`global_cache_size`)
can't be downloaded whole, as it would push everything else out.

A file linked into a library, as Radarr's and Sonarr's imports do, has its start and end
downloaded straight away, so its first play starts at once. That's 32 MB and 8 MB, or 4 MB and 1 MB
of a file under 64 MB, so a library of books or music isn't downloaded whole.

When an episode that's been played is 95% through, the next one, the next file in the
folder it's linked into (or in its torrent's own folder, for a season pack), has its first
five minutes and its end downloaded, so it starts at once and plays while the rest arrives.
Five minutes is worked out from the playing episode's size and duration, from 64 MB to
1 GB; without a duration it's 5% of the file, up to 512 MB. Played means read on from
where it was for at least 30% of the file, and, when its duration is known, no faster than
twice real time: a library app reading the last minutes for the credits, or reading the
whole file at full speed, doesn't get the next episode downloaded.

Files under 100 MB, such as tracks, chapters and photos, work the same way, sooner: once half of one
has been read, the next is downloaded, whole if it's 64 MB or less. They're taken in order of their
numbers, so *Track 2* comes before *Track 10*. Reading only a track's tags doesn't count.

{{< screenshot name="files" alt="The Library's files" >}}

### Links

A link shows a file at a second path, such as a film filed the way your library names it.
In **Add link**, type part of a file's name or folder to search the mount, and pick the
file from the matches; every word typed has to appear in its path. Archives are found as
files, not searched inside.

Links, and the folders and files made in the mount, come back after a restart. A link
whose torrent is still loading appears as soon as the torrent does.

Until then it's marked **Waiting for its torrent**; a link whose path isn't in the mount and
isn't waiting for anything is marked **Missing**. The line above the list counts both, and
**Needs you** in the menu beside the search box shows only those links.

{{< screenshot name="links" alt="The Library's links" >}}

### Shared

Local folders shared as torrents, each with its peers and, once the folder has been read, a
magnet link that follows its contents. The tab is there once you share one. They're set in the `servers` section of the [configuration](../configuration/#servers).
Others can only download them while **Upload** is on.

{{< screenshot name="servers" alt="The shared folders" >}}

## Cache

{{< screenshot name="cache" alt="What the cache holds, and what was downloaded and why" >}}

What the piece cache (`global_cache_size`) holds, torrent by torrent, under the same names as
the Library: how much of it each has, and when it was last read. The pieces read longest ago
are evicted first as the cache fills, so a film that played yesterday may need downloading
again today. **Free** removes a torrent's pieces now; they download again when it's next
played.

By default a tenth of the cache (`protected_cache_percent`) is kept for the start and end of
every file large enough to play, which only other files' starts can evict, so a film played
through doesn't make everything else wait for peers again. **Space used** also says how
long the latest files opened waited for their first byte, usually and at the slow end, and how
much of that share is in use.

**Downloaded** says what was downloaded in the last day and since distribyted started, and
why: read by a player or another app through the mount, linked into a library, got ready as
the next file, or prepared by hand. A row notes how much of it was downloaded a second
time because the cache had evicted it; much of that means the cache is too small.

## Setup

{{< screenshot name="setup" alt="Setup, with a lock on what the configuration file sets" >}}

Every setting in one place. Those with a lock are set in the [configuration](../configuration/) file, which wins over
this page; the rest can be changed here. The file that distribyted writes at first sets a few, such as the cache's size:
to change one of those here, take it out of the file and restart.

Speed limits, saving to disk and the cache's size are among those that change at once. Others, such as **Upload**,
**Connections** and **DHT**, wait for a restart, and say so after you save them. distribyted never restarts itself, as that would stop what's playing.
Logins, addresses, folders and routes are only shown. With `http.setup: view` in the file, all of it is.

**Pause** stops saving to disk and uploading, for everything, until **Resume**. What's being played goes on.
**Slower** asks how slow, and **Faster** goes back. To be slower at set times instead, save those speeds there and pick
**Slower hours**.

A higher limit, or **Faster**, can take a little while to show: peers already waiting for their turn under a very low
limit finish that wait first.

Each setting has a few usual choices. Any other value goes in the configuration file.

## Activity

The newest entries first, filtered by level. New entries appear as they're written. The
search box keeps the entries holding every word typed, in their message or fields, such as
a film's name, a path or a torrent's hash.

{{< screenshot name="logs" alt="Activity" >}}

## On a phone

Below 900 pixels wide the sidebar becomes a bar along the bottom with the same five places.
Log out is at the top right.

{{< screenshot name="mobile" alt="The dashboard and the Library on a phone" >}}
