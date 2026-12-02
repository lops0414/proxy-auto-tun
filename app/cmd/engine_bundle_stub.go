//go:build !bundle_engine

package main

// 默认构建不内嵌引擎；发布构建使用 -tags bundle_engine。
var embeddedEngine []byte
