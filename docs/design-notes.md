# Design Notes: Ordering, Archive Layout, and Smart Routing

## Ordered Release (`jobs/ordering.go`)

`readyFiles` walks `fsutil.ListUploadableWithInfo(st.Dest)` in natural path order:
- Before the downloader finishes (and outside rename jobs), it stops releasing files at the first pending file that has not yet settled (size unchanged for `3s` and `ModTime` at least `3s` old).
- It still updates size-tracking timestamps for later files in the same pass so they do not stall for an extra `3s` once the head-of-line file settles, and prunes stale `track` entries for files that were uploaded or removed.
- `.part`, `.crdownload`, `.torrent`, and `.aria2` files are ignored by `fsutil` so partial downloads do not block or leak. Once the downloader finishes, all remaining pending files are released.

## Single-Pass Split-Group Uploads (`jobs/ordering.go`, `jobs/pipeline.go`)

`planUploadUnits` walks `files` once in natural order:
- When the first member of a multi-file split group (`SplitGroupKey`) is reached, the entire group is emitted as one `uploadUnit` and its remaining members are marked consumed.
- Earlier single files are never overtaken by later split-volume groups.
- If `processFile` splits an oversized file into parts during a non-nested upload, it returns `splitCreated = true` so `uploadStage` immediately re-lists rather than uploading later files ahead of the newly created split parts.

## Preserving User URL Order vs. Natural File Order

- `dl.ParseURLs`, `dl.Direct.Download`, `dl.DownloadGofile`, and `gdrive.Downloader.DownloadLink` no longer re-sort the user's input URL list, preserving the explicit order given by the user.
- Downloaded files on disk are still sorted naturally by final filename (`fsutil.SortNatural` / `fsutil.SortNaturalFileInfo` / `fsutil.NaturalPathLess`).
- `fsutil.NaturalCompare` unifies `NaturalLess` and `NaturalPathLess` so case-insensitive equal directory components (such as `"Dir"` and `"dir"`) satisfy strict weak ordering.

## Per-Archive Extraction Layout (`jobs/pipeline.go`)

- `handleArchive` allocates a stable per-archive slot `id := st.sess.archiveID(rel)` and extracts into `filepath.Join(st.Extract, id)`.
- `uploadExtracted` lists uploadable files from that per-archive directory, while `processFile` keeps `root = st.Extract` so persisted keys are `extract/<id>/<rel>`.
- Identical member filenames across multiple archives no longer collide on `st.isPending(key)` or `convertedBefore(key)`, and each archive's extract subdirectory is removed once its files are processed.

## Offline Mixed-URL Routing (`jobs/smart.go`)

- `ClassifyURL` classifies each URL offline without network I/O into `drive`, `mega`, `gofile`, `torrent` (magnet/torrent/metalink/ftp), `direct`, or `web`.
- `smartSource` matches JSON-list jobs with no forced `-e/--engine` that span 2+ distinct classes, groups consecutive batchable URLs (`drive`, `mega`, `gofile`, `direct`) while isolating `torrent` and `web` URLs one per group, and executes each group sequentially in `g01`, `g02`, ... subdirectories.
- Group failures are recorded via `addSkip` so remaining groups continue; the job fails only if every group fails.
