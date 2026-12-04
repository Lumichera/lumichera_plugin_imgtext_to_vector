//go:build !windows

package panel

import "os/exec"

func startServiceProcess(cmd *exec.Cmd) (func() error, error) {
	return nil, cmd.Start()
}
