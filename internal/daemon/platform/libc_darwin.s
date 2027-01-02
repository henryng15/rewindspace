// Trampolines into libSystem for the functions x/sys/unix does not wrap, as
// in x/sys/unix itself. They keep the build CGO_ENABLED=0.

#include "textflag.h"

TEXT libc_setiopolicy_np_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_setiopolicy_np(SB)
GLOBL	·setiopolicyAddr(SB), RODATA, $8
DATA	·setiopolicyAddr(SB)/8, $libc_setiopolicy_np_trampoline<>(SB)

TEXT libc_getiopolicy_np_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_getiopolicy_np(SB)
GLOBL	·getiopolicyAddr(SB), RODATA, $8
DATA	·getiopolicyAddr(SB)/8, $libc_getiopolicy_np_trampoline<>(SB)

TEXT libc_proc_pid_rusage_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_proc_pid_rusage(SB)
GLOBL	·procPidRusageAddr(SB), RODATA, $8
DATA	·procPidRusageAddr(SB)/8, $libc_proc_pid_rusage_trampoline<>(SB)
