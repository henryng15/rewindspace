#!/usr/bin/env bash
# Filesystem evidence runs for the allow-list of spec 6.1 (T1.8.9); see
# docs/spikes/filesystem-evidence.md. For each type it makes a loop image,
# mounts it and runs the Go suites with TMPDIR on it, so that every
# workspace and store of the tests is on that filesystem. Go runs as the
# calling user; sudo is used only to mount, chown and unmount.
set -euo pipefail
export LC_ALL=C
PATH="$PATH:/usr/sbin:/sbin"

usage() {
	cat <<'USAGE'
usage: scripts/fs-evidence.sh [--dry-run] [--racy-only] [--output FILE] [ext4|btrfs|xfs ...]

  --dry-run      print the commands; no sudo, mkfs or mount (also
                 FS_EVIDENCE_DRY_RUN=1). The test selections are still checked.
  --racy-only    run only TestRacyRuleOnThisKernel; no sudo or mount
  --output FILE  results file (also FS_EVIDENCE_OUT); default under
                 ${TMPDIR:-/tmp}. Full go output goes to FILE.logs/
  RWS_LAZYFS     a lazyfs binary: also run the power-loss suite per type
USAGE
}

# Suites per filesystem type: label, mode, package, -run regex. Every
# alternative of a regex must match a test, or the script fails.
# race: go test -race, as in ci.yml. plain: without it, so that S-17 and S-18
# run at full size and S-18 keeps its time budget.
suites=(
	'watcher-T1.2.3 race ./internal/capture ^(TestWatcher|TestInotify|TestWalkDirs)'
	'reconcile-T1.2.4 race ./internal/capture ^(TestScan|TestUnwatchedLoop|TestEventScanDir)'
	'scenarios plain ./tests/e2e ^(TestS01RiskyDeleteUndo|TestS04SedBurst|TestS05RenameThenDelete|TestS06EditorAndTerminalSplit|TestS07AtomicSaves|TestS13WatchLimit|TestS14QueueOverflow|TestS17LargeBinaryEdits|TestS18RestoreTenThousand|TestS19DaemonDown)$'
	# S-20 has no end-to-end test (T1.8.1); these cover it.
	'S-20-capture race ./internal/capture ^(TestSchedScanAfterClockStepBack|TestReadFileRacyClockStep)$'
	'S-20-daemon race ./internal/daemon ^(TestQuotaClockGuard|TestClockSuspect|TestEventsIngestClampKeepsOrder)$'
)
powerloss='power-loss-T1.8.2 race ./tests/fault/powerloss ^(TestPowerLoss|TestLazyFSLosesUnsyncedWrites)$'
racy_test='^TestRacyRuleOnThisKernel$'

die() {
	echo "fs-evidence: $*" >&2
	exit 2
}

dry_run=${FS_EVIDENCE_DRY_RUN:-0}
racy_only=0
out=${FS_EVIDENCE_OUT:-${TMPDIR:-/tmp}/rewindspace-fs-evidence-$(date -u +%Y%m%dT%H%M%SZ).md}
types=()
while (($#)); do
	case $1 in
	--dry-run) dry_run=1 ;;
	--racy-only) racy_only=1 ;;
	--output)
		(($# > 1)) || die "--output needs a file"
		out=$2
		shift
		;;
	ext4 | btrfs | xfs) types+=("$1") ;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		usage >&2
		exit 2
		;;
	esac
	shift
done
((${#types[@]})) || types=(ext4 btrfs xfs)

out=$(realpath -m -- "$out")
cd "$(dirname "${BASH_SOURCE[0]}")/.."

# need TOOL PACKAGE
missing=()
need() {
	command -v "$1" >/dev/null || missing+=("$1 $2")
}
need go "golang (see CONTRIBUTING.md)"
need gcc gcc
if ((!racy_only)); then
	need sudo sudo
	need findmnt util-linux
	need unshare util-linux
	need vim vim # S-07 skips without it
	need mkfs.ext4 e2fsprogs
	need mkfs.btrfs btrfs-progs
	need mkfs.xfs xfsprogs
fi
if ((${#missing[@]})); then
	for m in "${missing[@]}"; do
		echo "fs-evidence: ${m%% *} is missing: sudo apt install ${m#* }" >&2
	done
	{ ((dry_run)) && command -v go >/dev/null; } || exit 2
fi
((dry_run || racy_only)) || [[ $(id -u) != 0 ]] || die "run as a normal user, not as root: go must not run as root"

go_cmd() { # mode package regex; sets cmd
	cmd=(go test -count=1 -v -timeout 30m -run "$3" "$2")
	if [[ $1 == race ]]; then
		cmd=(env CGO_ENABLED=1 go test -race "${cmd[@]:2}")
	fi
}

# check_selection package regex: every alternative of the regex names a test.
check_selection() {
	local listed alts alt exact=0
	listed=$(go test -list "$2" "$1") || die "go test -list failed for $1"
	listed=$(grep '^Test' <<<"$listed") || die "$2 matches no test in $1"
	alts=${2#^}
	alts=${alts%$}
	alts=${alts#(}
	alts=${alts%)}
	[[ $2 == *'$' ]] && exact=1
	for alt in ${alts//|/ }; do
		if ((exact)); then
			grep -qx -- "$alt" <<<"$listed" || die "no test $alt in $1"
		else
			grep -q -- "^$alt" <<<"$listed" || die "$alt matches no test in $1"
		fi
	done
	echo "selection ok: $1 $2: $(wc -l <<<"$listed") tests"
}

selected=("${suites[@]}" "$powerloss")
((racy_only)) && selected=()
for s in "${selected[@]}"; do
	read -r _ _ pkg re <<<"$s"
	check_selection "$pkg" "$re"
done
check_selection ./internal/capture "$racy_test"

if ((dry_run)); then
	echo "results file: $out"
	if ((!racy_only)); then
		for t in "${types[@]}"; do
			img="\$work/$t.img" mnt="\$work/$t"
			case $t in
			ext4) echo "mkfs.ext4 -q -F $img" ;;
			*) echo "mkfs.$t -q -f $img" ;;
			esac
			echo "sudo mount -o loop $img $mnt"
			echo "sudo chown $(id -u):$(id -g) $mnt"
			for s in "${suites[@]}" "$powerloss"; do
				read -r label mode pkg re <<<"$s"
				if [[ $label == power-loss* && -z ${RWS_LAZYFS:-} ]]; then
					echo "# $label skipped: RWS_LAZYFS not set"
					continue
				fi
				go_cmd "$mode" "$pkg" "$re"
				echo "TMPDIR=$mnt/t ${cmd[*]@Q}"
			done
			echo "sudo umount $mnt"
		done
	fi
	go_cmd plain ./internal/capture "$racy_test"
	echo "${cmd[*]@Q}"
	exit 0
fi

logs=$out.logs
mkdir -p "$(dirname "$out")" "$logs"
# A short path: the tests put Unix sockets below TMPDIR.
work=$(mktemp -d /tmp/rwsfs.XXXXXX)
mkdir "$work/gotmp"
mounted=
keepalive=

unmount() {
	[[ -n $mounted ]] || return 0
	sudo umount "$mounted" || sudo umount -l "$mounted" || return 1
	mounted=
}

cleanup() {
	unmount || echo "fs-evidence: could not unmount $mounted; unmount it, then remove $work" >&2
	[[ -z $keepalive ]] || kill "$keepalive" 2>/dev/null || true
	# Never remove a folder with a filesystem still mounted in it.
	[[ -n $mounted ]] || rm -rf --one-file-system "${work:?}"
}
trap cleanup EXIT

version() { # tool args...: its first output line
	local v
	v=$("$@" 2>&1) || v=unavailable
	echo "${v%%$'\n'*}"
}

kernel=$(uname -r)
if [[ $(printf '%s\n' "${kernel%%-*}" 6.13 | sort -V | head -n1) == 6.13 ]]; then
	before613=no
else
	before613=yes
fi
commit=$(git rev-parse HEAD 2>/dev/null || echo unknown)
[[ -z $(git status --porcelain 2>/dev/null) ]] || commit="$commit (with local changes)"

{
	echo "# Filesystem evidence run"
	echo
	echo "- date: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
	echo "- kernel: $kernel (before 6.13: $before613)"
	# shellcheck source=/dev/null
	echo "- distro: $(. /etc/os-release && echo "$PRETTY_NAME")"
	echo "- commit: $commit"
	echo "- go: $(version go version)"
	if ((!racy_only)); then
		echo "- e2fsprogs: $(version mkfs.ext4 -V)"
		echo "- btrfs-progs: $(version mkfs.btrfs --version)"
		echo "- xfsprogs: $(version mkfs.xfs -V)"
		echo "- vim: $(version vim --version)"
		echo "- RWS_LAZYFS: ${RWS_LAZYFS:-not set}"
	fi
} >"$out"

failed=()
skipped=0 # skips over all suites: a skip is not evidence

# run_suite TYPE TMPDIR label mode package regex; an empty TMPDIR keeps the
# caller's.
run_suite() {
	local type=$1 tmp=$2 label=$3 log status=PASS pass fail skip shown
	log=$logs/$type-$label.log
	go_cmd "$4" "$5" "$6"
	shown="${cmd[*]@Q}"
	echo "== $type $label"
	if [[ -n $tmp ]]; then
		shown="TMPDIR=$tmp $shown"
		TMPDIR=$tmp GOTMPDIR=$work/gotmp "${cmd[@]}" 2>&1 | tee "$log" || status=FAIL
	else
		"${cmd[@]}" 2>&1 | tee "$log" || status=FAIL
	fi
	pass=$(grep -c '^--- PASS' "$log" || true)
	fail=$(grep -c '^--- FAIL' "$log" || true)
	skip=$(grep -cE '^ *--- SKIP' "$log" || true)
	((pass > 0)) || status=FAIL
	skipped=$((skipped + skip))
	[[ $status == PASS ]] || failed+=("$type $label")
	{
		echo
		echo "### $type $label: $status (passed $pass, failed $fail, skipped $skip)"
		echo
		echo "\`$shown\`"
		echo
		echo '```'
		grep -E '^--- (PASS|FAIL)|^ +--- FAIL|^(ok|FAIL|panic:)' "$log" || true
		# A skip with the line before it, which gives the reason.
		grep -E -B1 '^ *--- SKIP' "$log" || true
		grep -E 'second writes left the stat equal' "$log" || true
		echo '```'
	} >>"$out"
}

# setup TYPE: an image of that type, mounted on $work/TYPE, owned by the
# caller. The image is sparse, so it takes only what the tests write.
setup() {
	local type=$1 img=$work/$1.img mnt=$work/$1 force=-f got
	[[ $type != ext4 ]] || force=-F
	truncate -s 4G "$img" || return 1
	"mkfs.$type" -q "$force" "$img" || return 1
	mkdir "$mnt" || return 1
	sudo mount -o loop "$img" "$mnt" || return 1
	mounted=$mnt
	sudo chown "$(id -u):$(id -g)" "$mnt" || return 1
	mkdir "$mnt/t" || return 1
	got=$(findmnt -no FSTYPE -T "$mnt/t") || return 1
	if [[ $got != "$type" ]]; then
		echo "fs-evidence: $mnt/t is on $got, not $type" >&2
		return 1
	fi
}

if ((!racy_only)); then
	sudo -v || die "sudo is needed to mount the images"
	# Keep the sudo ticket, so that unmounting does not prompt mid-run; the
	# loop ends with this script, even if it is killed.
	main_pid=$$
	while kill -0 "$main_pid" 2>/dev/null && sudo -n -v 2>/dev/null; do sleep 60; done >/dev/null 2>&1 &
	keepalive=$!

	for t in "${types[@]}"; do
		printf '\n## %s\n' "$t" >>"$out"
		if ! setup "$t"; then
			failed+=("$t setup")
			printf '\nSetup FAILED (mkfs or mount).\n' >>"$out"
		else
			printf '\nMount: %s\n' "$(findmnt -no SOURCE,TARGET,FSTYPE,OPTIONS -T "$work/$t/t")" >>"$out"
			for s in "${suites[@]}" "$powerloss"; do
				read -r label mode pkg re <<<"$s"
				if [[ $label == power-loss* && -z ${RWS_LAZYFS:-} ]]; then
					printf '\n### %s %s: skipped: RWS_LAZYFS not set\n' "$t" "$label" >>"$out"
					continue
				fi
				run_suite "$t" "$work/$t/t" "$label" "$mode" "$pkg" "$re"
			done
		fi
		unmount || die "could not unmount $mounted"
		rm -f "${work:?}/${t:?}.img"
	done
fi

# Once, on the default TMPDIR: it tests the kernel's timestamps (spec 8).
printf '\n## Racy rule on this kernel (before 6.13: %s)\n\nTMPDIR filesystem: %s\n' \
	"$before613" "$(findmnt -no FSTYPE -T "${TMPDIR:-/tmp}" 2>/dev/null || echo unknown)" >>"$out"
run_suite kernel "" racy-T1.2.7 plain ./internal/capture "$racy_test"

if ((${#failed[@]})); then
	printf '\n## Result: FAIL (%d skipped)\n\n' "$skipped" >>"$out"
	printf -- '- %s\n' "${failed[@]}" >>"$out"
else
	printf '\n## Result: PASS (%d skipped)\n' "$skipped" >>"$out"
fi
echo "results: $out"
((${#failed[@]} == 0))
