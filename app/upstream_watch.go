package app

import (
	"context"
	"time"

	"proxy-auto-tun/netstack"
	"proxy-auto-tun/proxy"
)

// watchUpstream 是运行中的上游发现：只读 TCP 监听表，
// 只有“当前端口消失 + 唯一新候选”才做一次最小协议验证。
func (c *Controller) watchUpstream() {
	s := c.sess
	if s == nil || s.px == nil {
		return
	}
	current := s.px.Port
	listeners, err := netstack.ListeningPorts()
	if err != nil {
		return
	}
	if hasPort(listeners, current) {
		return // 当前端口还活着，不做任何探测。
	}

	candidate, ok := decideCandidate(current, listeners, c.baseline, c.lastProbe, time.Now())
	if !ok {
		return // 没有唯一候选或仍在冷却：不猜、不全端口扫描。
	}
	c.lastProbe[candidate] = time.Now()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	px, err := proxy.Probe(ctx, proxyHostPort(candidate), 3*time.Second, c.cfg.ProxyUser, c.cfg.ProxyPass)
	if err != nil {
		if c.log != nil {
			c.log.Warnf("候选上游 127.0.0.1:%d 验证失败: %v；不切换", candidate, err)
		}
		return
	}

	if c.log != nil {
		c.log.Infof("上游端口消失: 127.0.0.1:%d；发现候选上游 %s，切换数据面（TUN 会重建）", current, px.Describe())
	}
	c.cfg.ProxyAddr = px.Addr()
	c.cfg.ProxyPorts = nil
	c.stop()
	if err := c.start(context.Background()); err != nil && c.log != nil {
		c.log.Errorf("切换到候选上游失败: %v", err)
	}
}

func (c *Controller) refreshBaseline() {
	listeners, err := netstack.ListeningPorts()
	if err != nil {
		c.baseline = nil
		return
	}
	c.baseline = make(map[uint16]struct{}, len(listeners))
	for _, port := range listeners {
		c.baseline[port] = struct{}{}
	}
}

func hasPort(ports []uint16, want uint16) bool {
	for _, port := range ports {
		if port == want {
			return true
		}
	}
	return false
}

func proxyHostPort(port uint16) string {
	return proxyHost + ":" + itoa(int(port))
}

const proxyHost = "127.0.0.1"

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [6]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
func uniqueNewPort(listeners []uint16, baseline map[uint16]struct{}) (uint16, bool) {
	var candidates []uint16
	for _, port := range listeners {
		if port == 0 {
			continue
		}
		if _, seen := baseline[port]; seen {
			continue
		}
		if !hasPort(candidates, port) {
			candidates = append(candidates, port)
		}
	}
	if len(candidates) != 1 {
		return 0, false
	}
	return candidates[0], true
}

// decideCandidate 只做纯决策：当前端口消失、恰好一个基线外候选、且不在冷却期。
func decideCandidate(current uint16, listeners []uint16, baseline map[uint16]struct{}, lastProbe map[uint16]time.Time, now time.Time) (uint16, bool) {
	if hasPort(listeners, current) {
		return 0, false
	}
	candidate, ok := uniqueNewPort(listeners, baseline)
	if !ok {
		return 0, false
	}
	if last, seen := lastProbe[candidate]; seen && now.Sub(last) < 60*time.Second {
		return 0, false
	}
	return candidate, true
}
