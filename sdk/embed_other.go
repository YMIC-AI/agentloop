//go:build !((linux && (amd64 || arm64)) || (windows && amd64))

package agentloop

var daemonGz []byte
