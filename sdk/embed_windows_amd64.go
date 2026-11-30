package agentloop

import _ "embed"

//go:embed bin/agentloopd-windows-amd64.exe.gz
var daemonGz []byte
