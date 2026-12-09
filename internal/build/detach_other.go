//go:build !unix

package build

func detachRemoveDir(string) bool { return false }
