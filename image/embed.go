package image

import _ "embed"

//go:embed init.sh
var InitScript string

//go:embed docker-lazy.sh
var DockerLazyScript string
