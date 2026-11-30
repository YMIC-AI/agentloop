// agentloopd 由公开 Go SDK 启动，协议见 internal/daemon。
package main

import (
	"fmt"
	"os"

	"github.com/ymic-ai/agentloop/internal/daemon"
)

func main() {
	out, err := protocolOut()
	if err != nil {
		fmt.Fprintln(os.Stderr, "agentloopd:", err)
		os.Exit(1)
	}
	os.Stdout = os.Stderr
	if err := daemon.Serve(os.Stdin, out); err != nil {
		fmt.Fprintln(os.Stderr, "agentloopd:", err)
		os.Exit(1)
	}
}
