//go:build bundle_engine

package main

import _ "embed"

//go:embed sing-box.exe
var embeddedEngine []byte
