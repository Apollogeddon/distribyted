---
title: What works with what
description: How films, music, books, comics, photos and games open through distribyted, and when to save them to disk instead.
weight: 3
---

distribyted shows any file, and downloads the parts that are read. How well that suits a kind of file
depends on how the app for it reads.

| Kind | Formats | How it opens |
| :--- | :--- | :--- |
| Films and shows | MKV, MP4, WebM, MOV, AVI, TS, WMV | Plays while it downloads. The next episode is got ready near the end of this one. |
| Music and audiobooks | FLAC, MP3, M4A, M4B, OGG, Opus, WAV | Plays while it downloads. The next track is got ready once half of this one was read. |
| Books | EPUB, PDF, MOBI | Opens after a few MB. |
| Comics | CBZ, CBR | Opens at the page, without the rest. The app opens the archive itself. |
| Photos | JPG, PNG, HEIC, RAW | Each downloads whole, and the next one with it. |
| Games and disc images | Cartridge files, ISO, CHD, BIN and CUE | Downloads what the emulator reads. Jumping around a large disc waits for each new part. |
| Archives | ZIP, RAR, 7Z | Opens as a folder, or as a file with [`archives: files`](../configuration/#routes). |

## Zipped games

Archives open as folders, but many emulators want the archive itself. Give those torrents a route of their
own:

```yaml
routes:
  - name: films
  - name: roms
    archives: files
```

A change to `archives` takes effect after a restart. Links to an archive follow it. Links to something inside one
stop working while it's shown as a file, and come back if you change it back.

## When to save to disk

Some apps read every byte of every file, which downloads the whole collection whatever distribyted does.
Give the route a [`save_folder`](../integration/#saving-everything-in-a-category) for:

- **Game managers** that check each file against a list.
- **Photo apps** that make thumbnails or look for faces.
- **Music apps** that fingerprint or measure the loudness of each track.

Apps that write beside the files need a folder of their own, as the mount doesn't keep what's written to it.
That's the case for an emulator's saves and for a Calibre library.

## What can be slow

- **Collections few people share.** Thousands of small files from one or two peers take a while, and each is asked
  for when it's opened.
- **Archives in many parts.** Opening one the first time reads the start of every part.
- **Large compressed archives.** A file deep inside is extracted from its start up to what's read.

## What doesn't open

- **Archives with a password**, and zips packed with bzip2. Show those as files with `archives: files`, and open them in an
  app that can.
