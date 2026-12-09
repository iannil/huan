//go:build !darwin

package output

import "errors"

const (
	openNoFollowFlag        = 0
	defaultWriteConcurrency = 8
)

func cloneFile(string, string) error { return errors.New("clonefile unsupported") }
