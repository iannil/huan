//go:build darwin

package output

import "golang.org/x/sys/unix"

const (
	openNoFollowFlag        = unix.O_NOFOLLOW
	defaultWriteConcurrency = 12
)

func cloneFile(src, dst string) error { return unix.Clonefile(src, dst, 0) }
