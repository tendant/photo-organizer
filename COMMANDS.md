# photo-organizer Commands Reference

Current command surface for scanning, backing up, searching, and verifying photo collections.

## Core Workflow

### scan
Create or update a manifest for a folder.

```bash
photo-organizer scan <folder>
photo-organizer scan <folder> --machine <machine-id>
photo-organizer scan <folder> --root ~/manifests
photo-organizer scan <folder> --no-cache --no-prune
```

Common flags:
- `--machine <id>`: override the machine label stored in the manifest.
- `--root <dir>`: write manifests under `<dir>/_Manifest/`.
- `--media-id <id>`: stable ID for removable media.
- `--no-cache`: recompute hashes instead of reusing manifest cache.
- The scan summary ends with `Manifest: N entries, X on disk`, and `manifests` lists each manifest's file size next to its file count.
- `--report`: show a file type summary (largest 8 types and a total) before scanning. It walks the folder an extra time, so it is off by default; `--no-report` is still accepted and does nothing.
- Big folders: a scan hashes and writes the manifest as it walks, holding only a few thousand files in memory (about 18 MB for 250,000 files on a rescan), so the size of the folder no longer limits it. Progress shows `N found, M processed`; `found` runs a little ahead of `processed` because the total is not known until the walk ends. If a scan is killed or the machine hangs, the hashes it already finished are kept in `<manifest>.partial.<n>` next to the manifest, and the next scan of that folder says `Resuming` and reuses them (`--no-cache` discards them). Manifests are kept in folder order; one written by an older version is sorted once on its next scan.
- `.photoignore`: patterns the scan skips (`name/` skips a folder at any depth, `*.ext` skips files; subfolders can have their own). A scan of a folder with none writes a default one (program files, games, caches, system folders, `*.tmp`) that you can edit; an existing one is never touched, and `.photoignore` itself is not recorded in manifests. `--no-ignore-file` stops the scan creating it (use it for read-only or curated folders). `organize --plan` never creates one. To write it without scanning: `photo-organizer ignore --init <folder>...`.
- **Skipped folders.** A scan skips dot-folders (`.rawstudio`, `.cache`, ...), `THMBNL`, `AVF_INFO` and `.fseventsd`. It does **not** skip `PRIVATE`: Sony cards keep their videos in `PRIVATE/M4ROOT/CLIP` (and AVCHD in `PRIVATE/AVCHD`), and without manifest rows `prune-sources` cannot verify or retire them.
- Pruning is the default: manifest entries for files no longer on disk are removed, so
  `dups` and `check-backup` never count a deleted file as a copy. It is skipped (with a
  warning) if the scan could not read some folders, or if it would remove over half the
  entries. `--no-prune` keeps them; `--prune` is still accepted and does nothing extra. A scan never drops more than half of a manifest at once (a sign the folder moved or a disk is unmounted); after emptying a folder on purpose, add `--force-prune`.

Rescan only part of a big folder: `scan <subfolder>` of a folder that already has a manifest updates
that manifest (only the rows under the subfolder are added, changed or pruned, and the 50% prune brake
looks at that part alone) instead of writing a second manifest. `--separate` gives the subfolder its own.

### dups
Find duplicate files across collected manifests.

```bash
photo-organizer dups
photo-organizer dups ~/manifests/_Manifest/*.csv
photo-organizer dups --top 50
```

Use this when you want file-level duplicate groups and storage totals.

### dup-folders
Find duplicate or highly overlapping folders.

```bash
photo-organizer dup-folders
photo-organizer dup-folders --top 20
photo-organizer dup-folders -s
photo-organizer dup-folders -s --min-devices 2   # only folders safe to archive
```

Use this before manual cleanup; it is usually easier to review whole-folder overlap than individual files.

The summary shows a **Devices** count (distinct non-removable machines a folder lives on) and an **Archive?** verdict: a folder is only safe to archive when it exists on **2+ durable devices**, so archiving one copy still leaves redundancy. Removable media (SD cards, USB) is never counted as a device. Use `--min-devices N` to list only folders you can safely archive while staying on at least N devices, and `--min-copies N` to filter by raw copy count.

### organize
Copy scattered photos into a new date-sorted library. **Source folders are never
modified** — they are only read.

```bash
photo-organizer organize /data/Photos-All ~/Pictures --dest /tankm1/media/Library          # dry run
photo-organizer organize /data/Photos-All ~/Pictures --dest /tankm1/media/Library --apply
photo-organizer organize /mnt/usb/DCIM --dest ~/Library --layout month --apply
photo-organizer organize ~/Cards --type video --dest ~/Library/videos --layout folder --apply   # one dated folder per source folder
photo-organizer organize /tankm1/media/Cards --type video --dest /tankm1/media/Library/videos --layout folder --move --apply   # rename into the library: no extra space, sources are gone

# Preview once, then copy exactly what you previewed
photo-organizer organize /data/Photos-All --dest ~/Library --save-plan ~/plan.json
photo-organizer organize --plan ~/plan.json            # re-check the plan, write nothing
photo-organizer organize --plan ~/plan.json --apply
```

Files land in `<library>/YYYY/YYYY-MM-DD/` (or `YYYY/YYYY-MM/` with
`--layout month`). The date comes from, in order of trust:

1. **EXIF** — JPEG, TIFF-based RAW (DNG, ARW, NEF, CR2...), and EXIF embedded in
   HEIC, CR3, RAF, ORF and RW2. The shutter time is preferred over the
   file-modified field.
2. **Video metadata** — the creation time in MP4/MOV/M4V/3GP. Phones write it in
   UTC, some cameras write local time; it is used as written.
3. **Filename** — `IMG_20240315_101010`, `DJI_...`, `2024-03-15`. A bare run of
   digits must stand alone, so counters like `IMG_120240315999` are not read as dates.
4. **File modified time** — last resort; copying or restoring a folder changes it.

The summary shows how many files were dated each way, warns about files that only
have a modified time, and warns when many files are dated January 1st (a camera
whose clock was never set — the tool cannot know the real date, so check those).
Implausible dates (before 1990, in the future) go to `undated/`.

- **Dry run by default.** Nothing is written until `--apply`.
- **Converges.** Content already in the library is skipped, so re-running after
  adding photos or after an interruption copies only what is missing.
- **Duplicates: hash by default, content on request.** By default (`--verify hash`)
  two files are the same when their size and the scan's hash (first and last 32 KB)
  match. No file content is read, and a source's hash is taken from its fresh manifest
  row (same size and modified time) when there is one, so a preview takes seconds to
  minutes, not hours. The summary says how many duplicates were matched this way. A
  copy that differs only in the middle of a file that keeps its size would be missed.
  For a proof, use the content modes below.
- **Content modes.** `--verify auto|full|quick`: size plus the scan hash nominates a
  candidate. Files up to 64 MB are then compared by a SHA-256 of every
  byte; larger files (videos) by SHA-256 of 16 pieces spread across the whole file,
  which is what keeps a multi-GB duplicate from costing a multi-GB read. The
  summary says how many duplicates were confirmed by sampling. A copy that differs
  only *between* the sampled pieces (a flipped bit, an in-place edit of the same
  length) would be missed; `--verify full` reads every byte of every file, and
  `--verify quick` samples anything over 1 MB.
- **Reads little.** The library is indexed from its own manifest (a row counts only while the
  file still has its recorded size and modified time), source hashes come from the sources'
  manifests the same way, and the capture date of each source file is remembered in
  `~/manifests/organize-dates.csv` (by path, size and modified time). A preview of tens of
  thousands of files takes seconds once the folders have been scanned.
- **Fast on re-runs.** Digests of library files are remembered in
  `<library>/_organize/index.csv`, keyed by size and modified time, so a file that
  has not changed is not read again. Only `--apply` writes it; a damaged or missing
  file is simply ignored. `--jobs N` (default 4) hashes N files at once; use
  `--jobs 1` when everything sits on one spinning disk.
- **Pairs stay together.** `IMG_1.CR3`, `IMG_1.JPG` and `IMG_1.xmp` (or
  `IMG_1.jpg.xmp`) share one date and folder. A sidecar always follows its own
  photo — even when two photos have identical sidecars, or the photo was already in
  the library (the sidecar is placed beside that copy). A sidecar that differs from
  the one already there is reported, never overwritten. Sidecars with no photo to
  attach to are ignored, as are empty files and macOS `._*` files. A camera's clip
  metadata travels with its clip too: Sony `C0416M01.XML` goes beside `C0416.MP4`
  and keeps its name. Only a clip in the same folder counts, so metadata whose clip
  was moved in an earlier run stays in the source.
- **Skips system folders.** `@eaDir`, `#recycle`, `.thumbnails`, `.Trash-*`,
  `$RECYCLE.BIN`, `*.lrdata`, every hidden folder (name starting with `.`, such as
  `.rawstudio`) and similar are not photos and are not copied; the summary says which
  were skipped. Hidden folders are left out because a scan never records them, and a
  saved plan is checked against the manifests when you apply it.
- **Use the right `--dest`.** Keep photos and videos in separate libraries
  (`Library/photos`, `Library/videos`). A run into the parent folder creates its own
  year folders there, outside both.
- **Tells you what it leaves behind.** Files that are not photos, videos or
  sidecars (`.pdf`, `.txt`, ...) are not copied. They are counted by extension in
  the summary — keep them before you retire or delete the source.
- **Safe to interrupt.** Ctrl-C (or SIGTERM) stops after discarding the file being
  copied, writes the log, and leaves only complete files; run the same command to
  continue. A second Ctrl-C quits immediately. If the process is killed outright, the
  leftover `.organize-tmp-*` files are reported by the next run and removed by
  `--apply` once they are over an hour old.
- **Checks free space** at the library before copying and refuses to start if the
  copy would not fit.
- **Never overwrites.** Same name with different content gets `_1`, `_2`...
  Files are written to a temporary name and linked into place.
- **Separate trees.** The library may not be inside a source, nor a source inside
  the library (symlinks are resolved before comparing).
- **Video time zone.** Phones record a video's creation time in UTC, so an evening
  clip can be filed under the next day. `--video-tz local` (this computer's zone) or
  `--video-tz America/New_York` converts video times before choosing the folder;
  the default `utc` uses them as written. Only video metadata is shifted — EXIF
  photo times are already local clock time. Cameras that store local time instead of
  UTC would be shifted wrongly, so pick the zone that matches most of your videos.
  Check the "Dates taken from" line and a few evening clips on a small folder first.
  Not valid with `--plan`: set it when you create the plan with `--save-plan`.
  The summary then adds a "Video times shown in <zone>" line with how many videos
  moved to a different day. Videos dated from the filename or modified time are not shifted.
- **Photos and videos separately.** `--type photo` or `--type video` handles only
  that kind (default `all`), so each can have its own library, verify mode and
  backup. Videos are laid out by date exactly like photos. A same-name group is
  classified whole: any photo makes it a photo group, so a RAW+JPG pair or a Live
  Photo's `.mov` stays with its photo; a group of only videos (plus `.lrf`/`.thm`
  sidecars) is a video group. The two runs never overlap and together equal one
  `all` run; audio is only handled by `all`. The summary says how many files were left
  for the other run. Not valid with `--plan`: set it with `--save-plan`.
  Example: `organize /data/Photos-All --type photo --dest /lib/photos --verify full`,
  then `--type video --dest /lib/videos`. Add `--verify full` when you want every byte compared.
- **Music.** `--type music` files songs (`.mp3 .m4a .flac .ogg .wma .ape .aac .opus .aiff`) as
  `Artist/Album (Year)/NN Title.ext` instead of by date, so give it its own library
  (`--dest /lib/music`). Artist, album, year, track and title come from the file's tags (ID3,
  MP4, FLAC, Ogg; the album artist wins on compilations; multi-disc albums get `1-01 Title`).
  Songs without tags, and tags that were decoded with the wrong character set (old Chinese or
  Japanese tags), fall back to the file and folder names: `Artist - Title` gives the artist,
  otherwise `Unknown Artist/<folder>/`. Cover images (`cover`, `folder`, `front`, `back`,
  `albumart*`) follow their songs into the album folder; a folder holding several albums
  leaves its artwork behind. `--layout` is refused. `.wav` is never music (recordings, sound
  effects). Other files (`.cue`, `.m3u`, `.nfo`, `.lrc`) stay in the source. `prune-sources
  --type music` retires the sources afterwards. A scan now records the music formats too, so
  rescan folders you want `prune-sources` to check.
- **`fix-music-tags <folder>... [--apply] [--report FILE]`.** Old MP3 tags are often GBK or
  Shift-JIS text labelled ISO-8859-1, so players show "ÐíÎ¡" for "许巍". This rewrites those text
  frames as Unicode with the same recovery as organize (ID3v2.2 tags become v2.3; a file with only
  an ID3v1 tag gets an ID3v2 tag built from it; the audio and ID3v1 tag stay as they were). Preview
  by default; run it on the library, then rescan the folder, sync the backup and rescan your player.
- **Saved plans.** `--save-plan FILE` (preview only) records every copy. `--plan FILE
  --apply` then copies exactly those files, even if new photos appeared since. Before
  copying it re-checks: if a source file is gone or changed, or a target name is now
  taken by other content, nothing is copied and you are asked to preview again.
  Targets already holding the planned content (an interrupted earlier run) are
  skipped, so re-running the same command resumes. The re-check reads the manifests of
  the source folders and the library, not the folders (a folder with no manifest is
  scanned once; run `scan` on the library to see new copies). `--check-files` looks at
  the real files instead; `--apply` always confirms the files it is about to copy. The plan file cannot be saved inside
  a source folder or the library; `--layout`, `--type`, `--verify` and `--jobs` are fixed by the plan.
- A log of every copy goes to `<library>/_organize/`, and the library manifest is
  refreshed so the copies count for `dups` and `check-backup`.

Once the library holds everything, `dup-folders` and `check-backup` tell you
which of the old folders are safe to retire with `archive`.

### storage-status
Show storage breakdown by machine, device, and backup state.

```bash
photo-organizer storage-status
```

### storage-plan
Recommend what to back up next.

```bash
photo-organizer storage-plan
```

## Backup And Archive

`backup` and `archive` answer different questions:

| | `backup` | `archive` |
|---|---|---|
| Question | "does a second copy exist?" | "can this folder leave my library?" |
| Layout | mirrors the source tree | dated snapshot folder |
| Repeat runs | converge — copy only what is missing | each run makes a new snapshot |
| Source folder | untouched | moved (kept with `--keep`) |

Both accept a local path or a remote `machine-id:/path` or `user@host:/path`.

### backup
Keep a second copy of a folder somewhere else.

```bash
photo-organizer backup ~/Photos --dest nas:/backups
photo-organizer backup ~/Photos --dest ubuntu@192.168.1.100:/backups
photo-organizer backup ~/Photos --dest /Volumes/External
photo-organizer backup ~/Photos --dest nas:/backups --all
```

The folder is mirrored into a folder of the same name inside the target, so the
first example fills `nas:/backups/Photos`. That keeps one target usable for
several folders: backing up `~/Photos` and `~/email-export` to `nas:/backups`
gives `nas:/backups/Photos` and `nas:/backups/email-export`, rather than merging
both trees and letting same-named files overwrite each other.

To back a folder up to a specific name, name it in the target:
`--dest nas:/backups/photos-2026` writes to `nas:/backups/photos-2026/Photos`.

Repeated runs are safe to schedule: files already at the destination, and files
that already have a copy on another durable machine, are skipped. `--all` copies
everything regardless.

Afterwards the destination is scanned — over SSH for a remote target, in place
for a local one — so the new copies count for `dups`, `check-backup`, and the
next `backup` run.

Remote destinations require SSH key access and `photo-organizer` installed on the
remote machine. A `user@host` that is not in `machines.conf` still transfers the
files, but the manifest refresh is skipped — add it with
`photo-organizer collect --add <machine-id>=user@host` to make the copy count.

`backup-missing` is the former name of this command and still works, with a
deprecation notice.

#### Progress

Each slow phase — working out what needs copying, the copy itself, and the
destination rescan — reports percent done, amount done, throughput, and an ETA.
The copy is accounted in **bytes**, not file counts, because photo sizes range
from a few MB to several GB.

```
Checking which files need backup...
  Checking  38%  4,731 / 12,431 files  1,204 files/s  ETA 1m04s
Backing up 1,204 files (5.4 GB)...
  Copying  63%  3.4 GB / 5.4 GB  742 / 1,204 files  58.1 MB/s  ETA 35s
```

Suppress it with `--no-progress`, or set `PHOTO_ORGANIZER_PROGRESS=0`. When
stderr is not a terminal the same information is printed as ordinary lines every
few seconds rather than redrawn in place, so logs and cron mail stay readable.

Two things worth knowing about the numbers on a **remote** backup:

- The rate is **source bytes per second, not link throughput**. `rsync`
  compresses and reuses blocks it finds at the destination, so fewer bytes cross
  the wire than are counted here. The figure answers "how fast is my backup
  progressing", which is what the ETA needs.
- The file list is sent to `rsync` in byte-bounded batches so progress can move
  during the transfer. `rsync` still decides what actually needs sending and
  still does per-file delta transfer — batching changes only how progress is
  measured. A file large enough to be its own batch reports byte-level progress
  where `rsync` supports `--info=progress2`, and otherwise names the file it is
  sending so a slow-moving line is explained.

### prune-sources

Finds source files that already have an identical copy in the library **and** in an independent backup, and optionally moves them out of the source. Nothing is deleted.

```bash
# scan the source, library and backup first, then:
photo-organizer prune-sources /data/Photos-All --library /lib/photos --backup /mnt/backup/photos --type photo --report prune.csv
photo-organizer prune-sources /data/Photos-All --library /lib/photos --backup /mnt/backup/photos --from-report prune.csv --holding /data/_pruned --apply
```

- Preview by default. `--apply` needs `--holding <folder>`; safe files are moved there with the same relative paths. A move never overwrites a file already there.
- **Rewritten MP3 tags.** After `fix-music-tags` the library copy of an MP3 has other tags than the source, so the manifest hashes differ and the source is kept as "not in library". `--audio-match` (manifest mode only) re-checks those MP3s by their audio data alone, ignoring the ID3v2 tag in front and the ID3v1 tag at the end; a file counts only if the same audio is in the library and in a backup. Only candidates are read. The summary says how many matched on audio, and the report's `match` column says `audio`.
- **Holding inside a source.** A drive that is both the source and the only place a move can go (a USB drive) can hold its own `--holding` folder, e.g. `prune-sources /mnt/usb --holding /mnt/usb/_holding/x`. Files already inside a holding folder are skipped, so a second run does not offer them again. A holding folder may not be, or contain, a whole source, and may not sit inside the library or a backup. Add `_holding/` to the source's `.photoignore` so a later `scan` does not record those files as copies.
- **Apple Photos libraries are read-only.** Files inside a `.photoslibrary` package (also `.photolibrary`, `.migratedphotolibrary`, `.aplibrary`) are never moved: `prune-sources` keeps them ("inside Apple Photos library") and `organize --move` copies them instead of renaming. `organize` takes photos only from `originals/` (or `Masters/` in old libraries) and skips thumbnails, derivatives and the database. Albums, edits and face tags live in the database and are not carried over; keep the package itself backed up.
- **One `--holding` per filesystem.** A move cannot cross filesystems, so when the sources live on several, repeat the flag (`--holding /tankm1/media/_holding/x --holding /data/_holding/x`): each file goes to the holding folder on its own filesystem, which need not exist yet. Before moving anything, `--apply` checks that every safe file has such a folder and that you may write to its source folder (a move removes it from there). If not, it lists the problem sources and changes nothing; the preview shows the same warnings.
- **`--verify manifest` (default)** matches by the hashes in fresh manifests and reads no photo data (seconds for tens of thousands of files). A file counts only while its size and modified time still equal its manifest row; anything new, edited or deleted since the scan is kept ("manifest out of date"). The hash is the scan's size + first/last 32 KB, plus the full hash where both rows have one, so a change in the middle of a file that keeps its size and modified time is not seen.
- **`--verify bytes`** compares every byte of the source, library and backup file instead. Slow (three reads per file), but a real proof.
- **`--from-report FILE`** applies an earlier preview's `--report` without redoing the comparison. It re-checks that each source, library and backup file still exists with the same size and was not modified after the report was written.
- The backup must be on a different device from the library, and neither may overlap a source or the holding folder. `--backup` can be repeated.
- **Holding folders.** Scan a folder you are about to delete with `scan <folder> --holding`: its manifest goes to `_Manifest/_holding/`, so `dups`, `dup-folders` and `check-backup` never count it as a copy, while `check-backup <folder>` and `prune-sources` still find it. A later plain `scan` of that folder updates the same manifest.
- Sidecars, files of the other `--type`, and files missing from the library or backup are always kept. Files the scan skips (thumbnail folders) are not in a manifest, so they are kept too.
- **After `--apply`, rescan the sources and the holding folders.** Moved files leave the sources, so over half of a source manifest's rows can go at once; the scan's prune brake then stops with `Skipping prune: would remove N of M entries`. Check that N matches what you moved, then rerun that scan with `--force-prune`.

### archive
Retire a folder into a dated snapshot and repoint the manifests at it.

```bash
photo-organizer archive ~/Photos/OldImport --dest /mnt/archive
photo-organizer archive ~/Photos/OldImport --dest nas:/archive
photo-organizer archive ~/Photos/OldImport --dest /mnt/archive --keep
```

Creates a folder such as `/mnt/archive/2026-06-20-143022-OldImport/`. The
timestamp keeps every snapshot distinct, so a later run never overwrites an
earlier one.

A local archive moves the folder, then prunes the old manifest entries and scans
the new location. `--keep` copies instead, leaving the source in place. A remote
archive always copies and always keeps the source — deleting across the network
is never automatic. Verify with `check-backup`, then remove the source yourself.

### restore
Restore files from an archive snapshot.

```bash
photo-organizer restore /mnt/archive/2026-06-20-143022-OldImport ~/Recovered
```

### list
List available timestamped archives.

```bash
photo-organizer list /mnt/archive
```

### verify-archive
Verify archive integrity against its manifest.

```bash
photo-organizer verify-archive ~/manifests/_Manifest/photos.csv
```

### sign
Sign a manifest with HMAC-SHA256.

```bash
photo-organizer sign ~/manifests/_Manifest/photos.csv --key "secret-key"
```

### fix
Repair a manifest/archive mismatch.

```bash
photo-organizer fix ~/manifests/_Manifest/photos.csv /mnt/archive/2026-06-20-143022-Photos
```

## Search And Inventory

### lookup
Show every place a file is stored.

```bash
photo-organizer lookup /data/Photos-All/IMG_0001.jpg   # by content (default)
photo-organizer lookup --name vacation                 # by name or path instead
```

By default the file is matched by **content**: size plus the scan hash (first and last 32 KB) against every manifest, so renamed and moved copies are found and a different file with the same name is not. The argument is a file on this machine (hashed on the spot if no manifest has it) or a path as a manifest records it. Copies in holding folders are listed and marked. `--name` lists manifest entries whose name or path matches and does not compare content; it is also how a folder name is searched (use `check-backup <folder>` for where a folder's files are copied).

### search
Search manifest contents.

```bash
photo-organizer search -name 'IMG_*'
photo-organizer search -path '2024'
photo-organizer search -hash abc123
photo-organizer search -size '100MB-500MB'
photo-organizer search -date 2024-07-01:2024-07-31
photo-organizer search -machine laptop
photo-organizer search -duplicates-only -group
photo-organizer search -csv results.csv
```

### lookup
Find one item and show its full manifest details.

```bash
photo-organizer lookup IMG_001
photo-organizer lookup vacation/beach.jpg
```

### manifests
List scanned folders and manifest status.

```bash
photo-organizer manifests
photo-organizer manifests --stalled
photo-organizer manifests --cleanup
photo-organizer manifests --remove ~/Photos/OldImport
```

### machines
List machines represented in manifests.

```bash
photo-organizer machines
```

## Remote Manifest Sync

### collect
Pull manifests from configured machines.

```bash
photo-organizer collect --add nas=user@nas.local
photo-organizer collect --list
photo-organizer collect
photo-organizer collect --from nas
photo-organizer collect --from nas --sync-delete
```

Machine config is stored at `~/manifests/machines.conf`.

## Cleanup Helpers

### check-backup
Check whether a folder is backed up and where copies exist.

```bash
photo-organizer check-backup ~/Photos
```
