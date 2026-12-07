//go:build !linux && !darwin

package harden

import "errors"

func readLocalKeys(string, string, int) ([]byte, error) {
	return nil, errors.New("host key audit requires Linux")
}
