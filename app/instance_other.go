//go:build !windows

// Package instance 在非 Windows 平台不做单实例限制（本项目主要目标平台是 Windows）。
package app

import "errors"

// ErrAlreadyRunning 已经有一个实例占着锁。
var ErrAlreadyRunning = errors.New("proxy-auto-tun 已有一个实例在运行")

// Acquire 非 Windows 平台直接放行，返回空的释放函数。
func Acquire(name string) (func(), error) {
	_ = name
	return func() {}, nil
}
