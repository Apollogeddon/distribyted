# Sample files

Each is a few KB, made by the tool most people would use, so the readers aren't only tested on
bytes their own tests wrote. They hold test patterns and random bytes, nobody's work.

- **Films and music:** five seconds of `ffmpeg`'s `testsrc` and `sine`, with `-bitexact`.
- **`.rar`:** `rar` 7.00, of `game.bin` and `notes.txt`: `-m0` (`copy`), `-m3` (`a`), `-v4k` (`split`),
  `-s` (`solid`), `-psecret` (`locked`) and `-hpsecret` (`hidden`).
- **`.7z`:** `py7zr`. `cut.7z.001` and on are `a.7z` in three pieces.
- **`.zip`, `.cbz` and `.epub`:** Python's `zipfile`. `bz.zip` uses bzip2, which distribyted can't read.
- **Photos and the PDF:** Pillow.
