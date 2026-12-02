//go:build windows

// Package instance 用 Windows 命名互斥锁保证同一时刻只有一个实例在改路由。
//
// 两个实例同时往 TUN 网卡上加/删 0.0.0.0/1 路由，后果不是"谁赢"，
// 而是路由表被反复撕扯、流量忽通忽断。所以这是硬性约束。
package app

import (
	"errors"
	"fmt"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ErrAlreadyRunning 已经有一个实例占着锁。
var ErrAlreadyRunning = errors.New("proxy-auto-tun 已有一个实例在运行")

var (
	kernel32         = windows.NewLazySystemDLL("kernel32.dll")
	procCreateMutexW = kernel32.NewProc("CreateMutexW")
	procCloseHandle  = kernel32.NewProc("CloseHandle")
	procSetLastError = kernel32.NewProc("SetLastError")
)

// Acquire 申请命名互斥锁。成功后返回释放函数（进程退出前调用）。
//
// 必须用 CreateMutexW 的 GetLastError 判断是否已存在：
// x/sys/windows 的封装只在 handle == 0 时返回错误，
// ERROR_ALREADY_EXISTS 会被它吞掉，拿不到"已有实例"这个信号。
func AcquireInstance(name string) (func(), error) {
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}

	// 先清空线程 last-error，否则可能读到上一条无关 API 的残留错误码。
	procSetLastError.Call(0)
	handle, _, lastErr := procCreateMutexW.Call(
		0, // lpMutexAttributes
		0, // bInitialOwner
		uintptr(unsafe.Pointer(namePtr)),
	)
	if handle == 0 {
		return nil, fmt.Errorf("创建命名互斥锁 %q 失败: %w", name, lastErr)
	}
	if errors.Is(lastErr, windows.ERROR_ALREADY_EXISTS) {
		procCloseHandle.Call(handle)
		return nil, ErrAlreadyRunning
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			procCloseHandle.Call(handle)
		})
	}, nil
}
