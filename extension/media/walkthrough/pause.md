# Pause protection

`Rewindspace: Pause Protection` stops capture for the folder, for example while a tool rewrites thousands of generated files.

While paused:

- The status bar shows `Paused`; its tooltip gives the time you paused.
- Changes made while paused are not saved. Each action taken while paused is still listed on the Timeline once it ends, marked `not copied`, with how many of its files have a copy from before the pause.
- A command that deletes many files is still reported, with the files that have a copy from before the pause.
- Checkpoints and restores are refused until you resume.

`Rewindspace: Resume Protection` scans the folder for what changed while paused, then protection continues. The pause stays in place after VS Code or the background service restarts.
