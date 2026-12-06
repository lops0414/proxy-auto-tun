package app

import (
	"net/netip"
	"testing"
	"time"
)

func TestStateString(t *testing.T) {
	cases := map[State]string{
		StateStopped:  "已停止",
		StateStarting: "启动中",
		StateRunning:  "运行中",
		StateDegraded: "提供商不可用",
		StateError:    "启动失败",
	}
	for st, want := range cases {
		if got := st.String(); got != want {
			t.Fatalf("%d.String() = %q, 期望 %q", st, got, want)
		}
	}
}

func TestConfigNormalize(t *testing.T) {
	var c Config
	c.normalize()
	if c.TUNName == "" || c.MTU <= 0 || !c.DNS.IsValid() {
		t.Fatalf("默认值未填充: %+v", c)
	}
	if c.Interval != 5*time.Second {
		t.Fatalf("默认健康检查间隔应为 5s，得到 %s", c.Interval)
	}
}

func TestDecideTrayMode(t *testing.T) {
	cases := []struct {
		name         string
		forceTray    bool
		trayExplicit bool
		argCount     int
		parentExpl   bool
		want         bool
	}{
		{"终端无参数 → CLI", false, false, 0, false, false},
		{"终端带参数 → CLI", false, false, 2, false, false},
		{"终端 attach 失败也保持 CLI", false, false, 0, false, false},
		{"双击（父进程 explorer、无参数）→ 托盘", false, false, 0, true, true},
		{"双击带参数 → CLI", false, false, 1, true, false},
		{"计划任务（父进程非 explorer）→ CLI", false, false, 0, false, false},
		{"显式 --tray → 托盘", true, true, 0, false, true},
		{"显式 --tray=false → CLI", false, true, 0, true, false},
	}
	for _, c := range cases {
		got := DecideTrayMode(c.forceTray, c.trayExplicit, c.argCount, c.parentExpl)
		if got != c.want {
			t.Fatalf("%s: DecideTrayMode = %v, 期望 %v", c.name, got, c.want)
		}
	}
}

func TestParsePrefixes(t *testing.T) {
	got := ParsePrefixes("10.0.0.0/8, 1.2.3.4 ,, 192.168.3.0/24")
	want := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.PrefixFrom(netip.MustParseAddr("1.2.3.4"), 32),
		netip.MustParsePrefix("192.168.3.0/24"),
	}
	if len(got) != len(want) {
		t.Fatalf("ParsePrefixes 数量 = %d, 期望 %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("[%d] = %s, 期望 %s", i, got[i], want[i])
		}
	}
}

func TestParsePorts(t *testing.T) {
	got, err := ParsePorts("7890, 57777")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != 7890 || got[1] != 57777 {
		t.Fatalf("ParsePorts = %v", got)
	}
	if _, err := ParsePorts("70000"); err == nil {
		t.Fatal("越界端口应报错")
	}
}
