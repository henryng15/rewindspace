#!/usr/bin/env bash
# Fetches and builds LazyFS for the power-loss suite (T1.8.2, spike S6 in
# docs/spikes/S6.md) into a cache folder outside the repository, without
# root. It prints the path of the lazyfs binary; run the suite with
#
#   RWS_LAZYFS="$(tests/fault/powerloss/build-lazyfs.sh)" go test ./tests/fault/powerloss/
#
# Needs git, cmake, a C++17 compiler, make and pkg-config. When the
# libfuse3 headers are installed (pkg-config fuse3, as with the Ubuntu
# package libfuse3-dev) they are used; otherwise libfuse is built from
# source into the cache with meson (installed into a Python venv there)
# and ninja. Running it again reuses what is built. RWS_LAZYFS_CACHE
# moves the cache.
set -euo pipefail

LAZYFS_TAG=0.3.1
LAZYFS_COMMIT=045a0b3a1126725e693934e29d3ba15e08cc39ec
LIBFUSE_TAG=fuse-3.14.0
LIBFUSE_COMMIT=3f65bb699cd2f0afe2b9519c39d29922229f2168
JOBS="${JOBS:-4}"

cache="${RWS_LAZYFS_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/rewindspace-dev/lazyfs}"
src="$cache/src"
prefix="$cache/prefix"
mkdir -p "$src" "$cache/bin"

log() { echo "build-lazyfs: $*" >&2; }

# fetch <url> <tag> <commit> <dir>: a shallow clone of tag, refused when
# the tag does not point at the pinned commit.
fetch() {
	if [ ! -d "$4" ]; then
		rm -rf "$4.tmp"
		git -c advice.detachedHead=false clone -q --depth 1 --branch "$2" "$1" "$4.tmp" >&2
		mv "$4.tmp" "$4"
	fi
	got="$(git -C "$4" rev-parse HEAD)"
	if [ "$got" != "$3" ]; then
		log "$1 $2 is at $got, want $3"
		exit 1
	fi
}

lazyfs="$src/lazyfs-$LAZYFS_TAG"
bin="$lazyfs/lazyfs/build/lazyfs"
if [ -x "$bin" ]; then
	ln -sf "$bin" "$cache/bin/lazyfs"
	echo "$cache/bin/lazyfs"
	exit 0
fi

fetch https://github.com/dsrhaslab/lazyfs "$LAZYFS_TAG" "$LAZYFS_COMMIT" "$lazyfs"

cflags=()
if ! pkg-config --exists fuse3; then
	if [ ! -f "$prefix/lib/pkgconfig/fuse3.pc" ]; then
		log "no libfuse3 headers on the system: building $LIBFUSE_TAG into $prefix"
		fetch https://github.com/libfuse/libfuse "$LIBFUSE_TAG" "$LIBFUSE_COMMIT" "$src/libfuse"
		if [ ! -x "$cache/venv/bin/meson" ]; then
			python3 -m venv "$cache/venv"
			"$cache/venv/bin/pip" install -q meson >&2
		fi
		# Only the library and its headers: fusermount3 must be the
		# system's (setuid root), which libfuse finds on PATH.
		"$cache/venv/bin/meson" setup "$src/libfuse/build" "$src/libfuse" --prefix="$prefix" --libdir=lib \
			-Dexamples=false -Dutils=false -Dtests=false >&2
		ninja -C "$src/libfuse/build" -j "$JOBS" >&2
		ninja -C "$src/libfuse/build" install >&2
	fi
	export CPATH="$prefix/include${CPATH:+:$CPATH}"
	export LIBRARY_PATH="$prefix/lib${LIBRARY_PATH:+:$LIBRARY_PATH}"
	cflags=(-DCMAKE_EXE_LINKER_FLAGS="-Wl,-rpath,$prefix/lib")
fi

log "building LazyFS $LAZYFS_TAG"
# libpcache fetches toml11 v3.7.1 and spdlog v1.10.0 (pinned by tag in
# its CMakeLists.txt).
cmake -S "$lazyfs/libs/libpcache" -B "$lazyfs/libs/libpcache/build" >&2
cmake --build "$lazyfs/libs/libpcache/build" -j "$JOBS" >&2
cmake -S "$lazyfs/lazyfs" -B "$lazyfs/lazyfs/build" -DLAZYFS_BUILD_TESTS=OFF "${cflags[@]}" >&2
cmake --build "$lazyfs/lazyfs/build" -j "$JOBS" >&2
ln -sf "$bin" "$cache/bin/lazyfs"
echo "$cache/bin/lazyfs"
