// Caddy with idle_exit, for test/e2e.sh.
package main

import (
	caddycmd "github.com/caddyserver/caddy/v2/cmd"

	_ "github.com/caddyserver/caddy/v2/modules/standard"
	_ "github.com/tarasglek/caddy-idle-exit"
)

func main() { caddycmd.Main() }
