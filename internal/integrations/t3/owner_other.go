//go:build !linux && !darwin

package t3

import (
	"errors"
	"net/url"
)

func processUID(int) (int, error) {
	return 0, errors.New("can't check a process's owner on this platform")
}

func ownedListener(*url.URL, int) error { return nil }
