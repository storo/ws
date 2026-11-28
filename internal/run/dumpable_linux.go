//go:build linux

package run

import "syscall"

// HardenProcess marks this process non-dumpable so that processes of the same user (agents,
// project code) cannot read its environment through /proc/<pid>/environ: that is where CI puts
// the token able to push and merge. Children keep their own, scrubbed environment.
func HardenProcess() {
	const prSetDumpable = 4
	_, _, _ = syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0)
}
