# Undo an action

When a command deletes or changes many files, Rewindspace tells you what it can bring back and what it cannot:

`Terminal command deleted 214 files (38.2 MiB). 198 can be restored, 16 were never captured.`

The restore preview is coming: until it lands, `Restore 198 files` says that restoring from a notification is not available yet. The preview will open before anything is written. It will list the files that changed after the action, which will be skipped, and the files with no copy. The current state will be saved first, except files the preview lists as not covered, so you can undo the restore.

## Try the Restore Demo

`Rewindspace: Try the Restore Demo` shows a restore from start to end without touching your folders:

1. It creates a new temporary folder and protects it.
2. It saves `demo.txt` there, then deletes it.
3. It finds the delete on that folder's Timeline and undoes it.
4. It checks that `demo.txt` is back with the same text.
5. It stops protecting the temporary folder, deletes its history and removes the folder.

A message then says how each step went.
