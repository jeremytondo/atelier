#include "textflag.h"

TEXT spawnTrampoline<>(SB),NOSPLIT,$0-0
	JMP libc_posix_spawn(SB)
GLOBL ·spawn(SB), RODATA, $8
DATA ·spawn(SB)/8, $spawnTrampoline<>(SB)

TEXT attrInitTrampoline<>(SB),NOSPLIT,$0-0
	JMP libc_posix_spawnattr_init(SB)
GLOBL ·attrInit(SB), RODATA, $8
DATA ·attrInit(SB)/8, $attrInitTrampoline<>(SB)

TEXT attrDestroyTrampoline<>(SB),NOSPLIT,$0-0
	JMP libc_posix_spawnattr_destroy(SB)
GLOBL ·attrDestroy(SB), RODATA, $8
DATA ·attrDestroy(SB)/8, $attrDestroyTrampoline<>(SB)

TEXT attrSetflagsTrampoline<>(SB),NOSPLIT,$0-0
	JMP libc_posix_spawnattr_setflags(SB)
GLOBL ·attrSetflags(SB), RODATA, $8
DATA ·attrSetflags(SB)/8, $attrSetflagsTrampoline<>(SB)

TEXT actionsInitTrampoline<>(SB),NOSPLIT,$0-0
	JMP libc_posix_spawn_file_actions_init(SB)
GLOBL ·actionsInit(SB), RODATA, $8
DATA ·actionsInit(SB)/8, $actionsInitTrampoline<>(SB)

TEXT actionsDestroyTrampoline<>(SB),NOSPLIT,$0-0
	JMP libc_posix_spawn_file_actions_destroy(SB)
GLOBL ·actionsDestroy(SB), RODATA, $8
DATA ·actionsDestroy(SB)/8, $actionsDestroyTrampoline<>(SB)

TEXT actionsDup2Trampoline<>(SB),NOSPLIT,$0-0
	JMP libc_posix_spawn_file_actions_adddup2(SB)
GLOBL ·actionsDup2(SB), RODATA, $8
DATA ·actionsDup2(SB)/8, $actionsDup2Trampoline<>(SB)

TEXT attrSetSigMaskTrampoline<>(SB),NOSPLIT,$0-0
	JMP libc_posix_spawnattr_setsigmask(SB)
GLOBL ·attrSetSigMask(SB), RODATA, $8
DATA ·attrSetSigMask(SB)/8, $attrSetSigMaskTrampoline<>(SB)

TEXT attrSetSigDefaultTrampoline<>(SB),NOSPLIT,$0-0
	JMP libc_posix_spawnattr_setsigdefault(SB)
GLOBL ·attrSetSigDefault(SB), RODATA, $8
DATA ·attrSetSigDefault(SB)/8, $attrSetSigDefaultTrampoline<>(SB)
