# See what changed

The Timeline view in the Rewindspace activity bar lists actions, newest first:

- `Terminal command`: files changed while a command ran in the terminal.
- `Git operation`: a checkout, merge, rebase or reset.
- `Editor saves`: files saved in VS Code.
- `External changes`: files changed by another program.
- Restores, and checkpoints you create with `Rewindspace: Create Checkpoint`.

Each row says how many files were created, modified and deleted, and how many can be restored. Expand a row to see each file and, for a file that cannot be restored, the reason, such as `never captured` or `excluded`. Right-click a row and choose `Undo this action` to open the restore preview.

The level of an action is in words: `best-effort` for changes Rewindspace captured as they happened, `checkpoint` for a checkpoint whose files were all stored, and `not copied` for an action taken while protection was paused: none of its changes were saved, and its row counts the files with a copy from before the pause, such as `198 of 214 have a pre-pause copy`.
