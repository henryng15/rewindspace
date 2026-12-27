# Know the limits

Rewindspace states what it can prove. Some changes are out of its reach:

- **Best-effort capture.** Rewindspace reads a file shortly after it changes. If the file changes again or is deleted before that read, the earlier version is missed. When Rewindspace knows, the expanded action in the Timeline marks the file `never captured`.
- **Size and exclusions.** Excluded paths and secret files you did not opt in are never captured. The 32 MiB size limit (`rewindspace.maxFileSizeMiB`) is stored but not applied yet, so larger files may still be captured.
- **Filesystems.** Only local ext4, btrfs and xfs folders are protected. Network drives and Windows drives in WSL are refused.
- **Not files.** Databases are protected only as their files. Processes, environment variables, Git remotes and cloud resources are not.
- **History length.** History is kept for at least 7 days (`rewindspace.retentionDays`) unless the quota runs out, when retention can drop to 3 and then 1 day. The quota is a disk quota of 5 GiB or 10% of the free space at registration, whichever is smaller (`rewindspace.quotaGiB`). Older versions can be removed once history needs the space; until then they can stay longer than 7 days.
- **Paused or stopped.** Nothing is captured while protection is paused or the background service is not running. Each such period is recorded as a gap, and the Protection Report counts the gaps of the last 24 hours.
