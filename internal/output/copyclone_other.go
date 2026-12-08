//go:build !darwin

package output

import "errors"

func cloneFile(string, string) error { return errors.New("clonefile unsupported") }
