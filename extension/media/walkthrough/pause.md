# Pause protection

`Rewindspace: Pause Protection` stops capture for the folder, for example while a tool rewrites thousands of generated files.

While paused:

- The status bar shows `Paused` and the time you paused.
- Changes are not saved. The Timeline marks actions of that time `not copied`.
- A command that deletes many files is still reported, with the files that have a copy from before the pause.
- Checkpoints and restores are refused until you resume.

`Rewindspace: Resume Protection` scans the folder for what changed while paused, then protection continues. The pause stays in place after VS Code or the background service restarts.
