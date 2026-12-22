package main

import "golang.org/x/sys/unix"

func swapSkillPaths(a, b string) error {
	return unix.RenamexNp(a, b, unix.RENAME_SWAP)
}
