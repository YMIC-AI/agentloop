//go:build !unix

package main

import "os"

// 只能换掉 os.Stdout 变量，事先保存了 os.Stdout 或直接写句柄的依赖仍会写进协议。
func protocolOut() (*os.File, error) { return os.Stdout, nil }
