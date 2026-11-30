package agentloop

import _ "embed"

//go:embed bin/agentloopd-linux-amd64.gz
var daemonGz []byte
