#!/bin/bash
# Spike S1 driver (docs/spikes/S1.md). Run from bench/spikes on WSL2:
#   ./s1/run.sh
# It watches a temp folder with the s1 watcher, runs the same file operations
# from Windows (powershell.exe through WSL interop) and from WSL, on drvfs
# (/mnt/c) and on the WSL ext4 disk, prints the events, then deletes every
# folder it created. The watcher runs under a 256 MiB memory cap.
set -eu
work=$(mktemp -d "${TMPDIR:-/tmp}/rws-s1-XXXXXX")
go build -o "$work/s1" ./s1
wintemp=$(powershell.exe -NoProfile -Command '$env:TEMP' | tr -d '\r')
id=$(basename "$work")
drv=$(wslpath -u "$wintemp")/$id        # drvfs side, for example /mnt/c/Users/x/AppData/Local/Temp/rws-s1-...
drv_w="$wintemp\\$id"
ext=$work/ext                            # WSL ext4 side
ext_w=$(wslpath -w "$ext")               # \\wsl.localhost\<distro>\... for Windows
trap 'rm -rf "$drv" "$work"' EXIT
mkdir -p "$drv/win" "$drv/wsl" "$ext/win" "$ext/wsl"

psops() { # $1 = folder as a Windows path
  powershell.exe -NoProfile -Command "
\$d='$1'
Set-Content -Path \"\$d\\a.txt\" -Value 'hello'; Start-Sleep -Milliseconds 400
Add-Content -Path \"\$d\\a.txt\" -Value 'more'; Start-Sleep -Milliseconds 400
[IO.File]::WriteAllText(\"\$d\\a.txt\", 'overwrite'); Start-Sleep -Milliseconds 400
Rename-Item -Path \"\$d\\a.txt\" -NewName 'b.txt'; Start-Sleep -Milliseconds 400
New-Item -ItemType Directory -Path \"\$d\\sub\" | Out-Null; Start-Sleep -Milliseconds 400
Set-Content -Path \"\$d\\sub\\c.txt\" -Value 'x'; Start-Sleep -Milliseconds 400
Remove-Item -Path \"\$d\\b.txt\"; Start-Sleep -Milliseconds 400
Remove-Item -Recurse -Path \"\$d\\sub\"
" | tr -d '\r'
}
wslops() { # $1 = folder as a Linux path, same operations as psops
  d=$1
  echo hello > "$d/a.txt"; sleep 0.4
  echo more >> "$d/a.txt"; sleep 0.4
  printf overwrite > "$d/a.txt"; sleep 0.4
  mv "$d/a.txt" "$d/b.txt"; sleep 0.4
  mkdir "$d/sub"; sleep 0.4
  echo x > "$d/sub/c.txt"; sleep 0.4
  rm "$d/b.txt"; sleep 0.4
  rm -r "$d/sub"
}
run() { # label, folder to watch, writer, writer's path, watch time
  echo "=== $1"
  systemd-run --user --scope -q -p MemoryMax=256M "$work/s1" -for "$5" "$2" > "$work/log" 2>&1 &
  sleep 1
  "$3" "$4"
  wait
  cat "$work/log"
}
run "drvfs, writer=Windows" "$drv/win" psops "$drv_w\\win" 14s
run "drvfs, writer=WSL" "$drv/wsl" wslops "$drv/wsl" 6s
run "ext4, writer=WSL" "$ext/wsl" wslops "$ext/wsl" 6s
run "ext4, writer=Windows via $ext_w" "$ext/win" psops "$ext_w\\win" 14s
