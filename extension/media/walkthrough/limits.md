# Know the limits

Rewindspace states what it can prove. Some changes are out of its reach:

- **Best-effort capture.** Rewindspace reads a file shortly after it changes. If the file changes again or is deleted before that read, the earlier version is missed. The Timeline says so when it knows: `a newer change at 15:41:55 was not captured`.
- **Size and exclusions.** Files over 32 MiB, excluded paths and secret files you did not opt in are never captured.
- **Filesystems.** Only local ext4, btrfs and xfs folders are protected. Network drives and Windows drives in WSL are refused.
- **Not files.** Databases are protected only as their files. Processes, environment variables, Git remotes and cloud resources are not.
- **History length.** History is kept for 7 days (`rewindspace.retentionDays`), within a disk quota of 5 GiB or 10% of the free space at registration, whichever is smaller (`rewindspace.quotaGiB`). Older versions are removed.
- **Paused or stopped.** Nothing is captured while protection is paused or the background service is not running. The Protection Report lists these gaps.
