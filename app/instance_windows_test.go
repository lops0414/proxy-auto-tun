//go:build windows

package app

import (
	"errors"
	"testing"
)

// 同一命名互斥锁第二次申请必须失败；释放后应能重新申请。
func TestAcquireSingleInstance(t *testing.T) {
	const name = `Local\proxy-auto-tun-test-mutex`

	release, err := AcquireInstance(name)
	if err != nil {
		t.Fatalf("首次 Acquire: %v", err)
	}

	if _, err := AcquireInstance(name); !errors.Is(err, ErrAlreadyRunning) {
		release()
		t.Fatalf("第二次 Acquire 应返回 ErrAlreadyRunning，得到 %v", err)
	}

	release()
	release() // 幂等

	release2, err := AcquireInstance(name)
	if err != nil {
		t.Fatalf("释放后重新 Acquire: %v", err)
	}
	release2()
}
