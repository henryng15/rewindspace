# See what changed

The Timeline view in the Rewindspace activity bar lists actions, newest first:

- `Terminal command`: files changed while a command ran in the terminal.
- `Git operation`: a checkout, merge, rebase or reset.
- `Editor saves`: files saved in VS Code.
- `External changes`: files changed by another program.
- Restores. Checkpoints come with Create Checkpoint.

Each row says how many files were created, modified and deleted, and how many can be restored. Expand a row to see each file and, for a file that cannot be restored, the reason, such as `never captured` or `excluded`.

The level of an action is in words: `best-effort` for changes Rewindspace captured as they happened, `checkpoint` for a checkpoint whose files were all stored (coming), and `not copied` for changes made while protection was paused.
