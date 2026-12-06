//go:build !darwin && !linux

package main

import "errors"

func lockState(string) (func(), error) {
	return nil, errors.New("sandboxd needs Linux or macOS")
}
