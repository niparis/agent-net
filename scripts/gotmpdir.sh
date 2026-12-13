# scripts/gotmpdir.sh: the temp folders for a script's go commands. Source it; it
# defines gotmp_default, gotmp_export, tmp_default and macos_tmp and prints
# nothing on its own.
#
# Go writes build and test binaries to GOTMPDIR and deletes them after each run,
# and the tests write their own temp files to TMPDIR. On Linux a tmpfs in RAM
# takes those writes when /dev/shm has room. The rule is the one the daemon uses
# for a worker's TMPDIR (internal/daemon/worker_tmp.go): a folder under /dev/shm
# when /dev/shm is a tmpfs with at least 4 GiB free for a user other than root.
#
# A sandbox can hide the host's /dev/shm folder, or make /dev/shm read-only, so
# a RAM folder is used only when it can be made and written here. GOTMP_SHM_ROOT
# replaces /dev/shm in tests. The OS sandbox tests copy the test binary out of
# /dev/shm before bubblewrap runs it, so these folders do not depend on bwrap.

# gotmp_ram_folder NAME prints /dev/shm/NAME when /dev/shm has room and NAME can be
# made and written there. Otherwise it prints nothing and fails.
gotmp_ram_folder() {
	gotmp_name=$1
	gotmp_shm_min_bytes=4294967296
	gotmp_shm_root=${GOTMP_SHM_ROOT:-/dev/shm}
	if [ -d "$gotmp_shm_root" ]; then
		# %T is the file system type, %S the fragment size, %a the free blocks for
		# a user other than root. Each is a single word.
		gotmp_stat=$(stat -f -c '%T %S %a' "$gotmp_shm_root" 2>/dev/null) || gotmp_stat=
		set -- $gotmp_stat
		if [ "${1-}" = tmpfs ] && [ -n "${2-}" ] && [ -n "${3-}" ] &&
			[ $(($2 * $3)) -ge "$gotmp_shm_min_bytes" ] &&
			mkdir -p "$gotmp_shm_root/$gotmp_name" 2>/dev/null &&
			[ -w "$gotmp_shm_root/$gotmp_name" ]; then
			printf '%s\n' "$gotmp_shm_root/$gotmp_name"
			return 0
		fi
	fi
	return 1
}

# gotmp_default prints the Go temp folder: the RAM folder when it is usable, else
# /tmp/agent-net-gotmp, else TMPDIR. A worker's sandbox lets it write its TMPDIR
# and not /tmp/agent-net-gotmp. GOTMP_DISK_DIR replaces the disk folder in tests.
gotmp_default() {
	gotmp_ram_folder agent-net-gotmp && return 0
	gotmp_disk=${GOTMP_DISK_DIR:-/tmp/agent-net-gotmp}
	# Writing is the only test a sandbox answers truly.
	if mkdir -p "$gotmp_disk" 2>/dev/null && ( : >"$gotmp_disk/.probe.$$" ) 2>/dev/null; then
		rm -f "$gotmp_disk/.probe.$$"
		printf '%s\n' "$gotmp_disk"
		return 0
	fi
	printf '%s\n' "${TMPDIR:-/tmp}"
}

# gotmp_export sets GOCACHE and GOTMPDIR for a proof script. GOCACHE is named
# before the script moves HOME, so its go commands keep the warm cache.
gotmp_export() {
	GOCACHE=${GOCACHE:-$(go env GOCACHE)}
	GOTMPDIR=${GOTMPDIR:-$(gotmp_default)}
	export GOCACHE GOTMPDIR
	mkdir -p "$GOTMPDIR"
}

# tmp_default prints the RAM folder for TMPDIR, and fails when there is none, so
# the caller leaves TMPDIR as it is.
tmp_default() {
	gotmp_ram_folder agent-net-tmp
}

# macos_tmp prints /private/tmp as the TMPDIR of a macOS run, and fails when the
# run keeps the caller's TMPDIR. $1 is the OS name and $2 the caller's TMPDIR, empty
# when unset. The default TMPDIR on macOS is a long /var/folders path. A unix
# socket path under it can pass the 104-byte limit, and then the socket tests
# fail. A TMPDIR of 30 bytes or less is kept. GOTMP_MAC_TMP replaces /private/tmp
# in tests.
#
# A sandbox can report the folder as writable and still refuse the write, and
# then every test that makes a temp folder fails. The folder is only chosen when
# a folder can really be made in it.
macos_tmp() {
	[ "$1" = Darwin ] || return 1
	if [ -n "$2" ] && [ "${#2}" -le 30 ]; then
		return 1
	fi
	macos_tmp_root=${GOTMP_MAC_TMP:-/private/tmp}
	[ -d "$macos_tmp_root" ] || return 1
	macos_tmp_probe=$macos_tmp_root/.agent-net-probe.$$
	mkdir "$macos_tmp_probe" 2>/dev/null || return 1
	rmdir "$macos_tmp_probe" 2>/dev/null || return 1
	printf '%s\n' "$macos_tmp_root"
}
