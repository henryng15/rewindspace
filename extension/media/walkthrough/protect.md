# Protect a folder

Rewindspace keeps versions of the files in a folder you protect, whoever changes them: the editor, a terminal command, Git or an AI agent.

When you open a folder, Rewindspace asks `Protect this folder?` with its file count and size. Choose `Protect`. It then asks `Protect secret files? They are stored encrypted on this machine only.` Secret files such as `.env` and `*.pem` stay excluded unless you choose `Yes`.

What is protected:

- Regular files and symlinks inside the folder. A size limit of 32 MiB per file (`rewindspace.maxFileSizeMiB`) is stored but not applied yet.
- Folders on a local ext4, btrfs or xfs filesystem.

What is not protected:

- Anything outside the folder, including your home folder.
- Excluded paths, such as `node_modules/` and your `rewindspace.exclude` rules.
- Network drives and Windows drives under `/mnt/` in WSL.
