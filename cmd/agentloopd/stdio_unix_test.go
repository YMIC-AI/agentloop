//go:build unix

package main

import (
	"bytes"
	"os"
	"os/exec"
	"syscall"
	"testing"
)

func TestProtocolOutIsolatesFd1(t *testing.T) {
	if os.Getenv("AGENTLOOPD_STDIO_CHILD") == "1" {
		out, err := protocolOut()
		if err != nil {
			os.Exit(2)
		}
		syscall.Write(1, []byte("noise\n"))
		os.Stdout.WriteString("noise2\n")
		out.WriteString("proto\n")
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestProtocolOutIsolatesFd1$")
	cmd.Env = append(os.Environ(), "AGENTLOOPD_STDIO_CHILD=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(err, stderr.String())
	}
	if stdout.String() != "proto\n" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	if !bytes.Contains(stderr.Bytes(), []byte("noise\n")) || !bytes.Contains(stderr.Bytes(), []byte("noise2\n")) {
		t.Fatalf("stderr = %q", stderr.String())
	}
}
