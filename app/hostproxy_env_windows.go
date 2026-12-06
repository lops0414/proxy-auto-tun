//go:build windows

package app

import (
	"errors"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

type envAdapterImpl struct{}

func envAdapter() Adapter { return &envAdapterImpl{} }

func (e *envAdapterImpl) Name() string { return "env" }

func (e *envAdapterImpl) keys() []string {
	return []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"}
}

func (e *envAdapterImpl) Snapshot() (AdapterValue, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Environment`, registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return AdapterValue{}, nil
		}
		return nil, err
	}
	defer k.Close()
	v := AdapterValue{}
	for _, key := range e.keys() {
		if s, _, err := k.GetStringValue(key); err == nil {
			v[key] = s
		} else {
			v[key] = ""
		}
	}
	return v, nil
}

func (e *envAdapterImpl) Apply(proxyURL string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, `Environment`, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	socks := "socks5h://" + proxyURL[len("http://"):]
	for _, key := range e.keys() {
		value := proxyURL
		if key == "ALL_PROXY" {
			value = socks
		}
		if err := k.SetStringValue(key, value); err != nil {
			return err
		}
	}
	broadcastEnvChange()
	return nil
}

func (e *envAdapterImpl) Restore(original AdapterValue) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, `Environment`, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	for _, key := range e.keys() {
		if v := original[key]; v != "" {
			if err := k.SetStringValue(key, v); err != nil {
				return err
			}
		} else {
			_ = k.DeleteValue(key)
		}
	}
	broadcastEnvChange()
	return nil
}

func broadcastEnvChange() {
	user32 := windows.NewLazySystemDLL("user32.dll")
	proc := user32.NewProc("SendMessageTimeoutW")
	p, err := windows.UTF16PtrFromString("Environment")
	if err != nil {
		return
	}
	var result uintptr
	_, _, _ = proc.Call(
		0xffff, // HWND_BROADCAST
		0x001A, // WM_SETTINGCHANGE
		0,      // wParam
		uintptr(unsafe.Pointer(p)),
		0x0002, // SMTO_ABORTIFHUNG
		1000,
		uintptr(unsafe.Pointer(&result)),
	)
}

var _ = syscall.Errno(0)
