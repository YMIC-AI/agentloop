package agentloop

import _ "embed"

//go:embed bin/agentloopd-linux-arm64.gz
var daemonGz []byte
