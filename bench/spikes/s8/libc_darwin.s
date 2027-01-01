// Trampolines into libSystem for the functions x/sys/unix does not wrap.
// They keep the build CGO_ENABLED=0, as x/sys/unix itself does.

#include "textflag.h"

TEXT libc_confstr_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_confstr(SB)
GLOBL	·confstrAddr(SB), RODATA, $8
DATA	·confstrAddr(SB)/8, $libc_confstr_trampoline<>(SB)

TEXT libc_setiopolicy_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_setiopolicy_np(SB)
GLOBL	·setiopolicyAddr(SB), RODATA, $8
DATA	·setiopolicyAddr(SB)/8, $libc_setiopolicy_trampoline<>(SB)

TEXT libc_getiopolicy_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_getiopolicy_np(SB)
GLOBL	·getiopolicyAddr(SB), RODATA, $8
DATA	·getiopolicyAddr(SB)/8, $libc_getiopolicy_trampoline<>(SB)

TEXT libc_fsync_volume_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_fsync_volume_np(SB)
GLOBL	·fsyncVolumeAddr(SB), RODATA, $8
DATA	·fsyncVolumeAddr(SB)/8, $libc_fsync_volume_trampoline<>(SB)

TEXT libc_proc_pid_rusage_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_proc_pid_rusage(SB)
GLOBL	·procRusageAddr(SB), RODATA, $8
DATA	·procRusageAddr(SB)/8, $libc_proc_pid_rusage_trampoline<>(SB)

TEXT libc_getpeereid_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_getpeereid(SB)
GLOBL	·getpeereidAddr(SB), RODATA, $8
DATA	·getpeereidAddr(SB)/8, $libc_getpeereid_trampoline<>(SB)

TEXT libc_freadlink_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_freadlink(SB)
GLOBL	·freadlinkAddr(SB), RODATA, $8
DATA	·freadlinkAddr(SB)/8, $libc_freadlink_trampoline<>(SB)
