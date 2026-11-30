package agentloop

import (
	"os/exec"
	"syscall"
)

// 从 GUI 程序启动时不弹控制台窗口
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}
