//go:build !linux && !darwin

package sandbox

import "errors"

type sessionStorage struct{ path string }

func openSessionStorage(string) (*sessionStorage, error) {
	return nil, errors.New("session storage supports Linux and macOS")
}
func (*sessionStorage) close() error { return nil }
