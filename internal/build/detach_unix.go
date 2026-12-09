//go:build unix

package build

import (
	"os/exec"
	"syscall"
)

func detachRemoveDir(path string) bool {
	cmd := exec.Command("/bin/rm", "-rf", path)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start() == nil
}
