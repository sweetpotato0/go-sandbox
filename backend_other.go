//go:build !linux && !darwin

package sandbox

import "errors"

func platformBackend(Limits) (backend, error) {
	return nil, errors.New("sandbox supports Linux and macOS")
}
