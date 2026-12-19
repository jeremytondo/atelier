//go:build !darwin

package mactest

import "os"

func cloneFile(*os.File, *os.Root, string) (*os.File, error) {
	return nil, os.ErrInvalid
}
