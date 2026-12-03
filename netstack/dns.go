package netstack

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"strings"
	"time"
)

// DNS 双查询竞速
//
// 旧行为：所有 53 端口一律改写为 --dns（默认 1.1.1.1:53）并经代理发出，
// 路由器提供的本地域名（nas.lan）和国内 CDN 解析全被带偏，国内网页打不开。
//
// 新行为：每条查询**同时**发给
//  1. 局域网 DNS（通常是路由器，直连，不经代理）
//  2. 代理侧 DNS（--dns，经代理，防污染）
//
// 取答案的规则（带本地优先权）：
//   - 内网/国内域名（本文件里的后缀与站点表）→ 本地答案一到就用，最快；
//   - 任何解析器返回私网/回环/链路本地地址 → 本地答案优先（局域网服务）；
//   - 其余域名 → 远端干净答案到了就用；远端失败/超时才回退本地。
//
// 这样 nas.lan、baidu.com 之类走 1ms 的局域网解析，google.com 走代理侧
// 的未污染解析，两边都查、谁合适用谁。

// localSuffixes 明确属于“内网/本地”的域名后缀。
var localSuffixes = []string{
	"lan", "local", "localdomain", "home", "home.arpa",
	"internal", "intranet", "router", "private",
}

// cnSuffixes 国内顶级/二级后缀；命中即优先本地解析。
var cnSuffixes = []string{
	"cn", "中国", "公司", "网络", "集团", "商城", "网店", "在线",
	"中文网", "政务", "公益",
	// 常见中文域名的 punycode 形式（QNAME 里看到的是这种）
	"xn--fiqs8s", "xn--55qx5d", "xn--3bst00m", "xn--xhq521b",
}

// cnDomains 常见国内站点（含其子域），用于“国内优先本地”的判断。
var cnDomains = []string{
	"baidu.com", "bdstatic.com", "baidupcs.com",
	"qq.com", "tencent.com", "gtimg.com", "qpic.cn", "wechat.com", "weixin.com",
	"taobao.com", "tmall.com", "alibaba.com", "1688.com", "alicdn.com",
	"aliyun.com", "alipay.com", "alipayobjects.com", "dingtalk.com",
	"jd.com", "jdcloud.com", "jdpay.com",
	"163.com", "126.com", "netease.com", "yeah.net",
	"sina.com.cn", "sina.cn", "weibo.com", "sohu.com", "ifeng.com",
	"bilibili.com", "hdslb.com", "biliapi.net",
	"douyin.com", "bytedance.com", "toutiao.com", "ixigua.com", "feishu.cn",
	"kuaishou.com", "meituan.com", "dianping.com", "pinduoduo.com", "yangkeduo.com",
	"xiaomi.com", "mi.com", "miui.com", "huawei.com", "honor.com",
	"vivo.com", "oppo.com", "realme.com", "oneplus.com",
	"ctrip.com", "qunar.com", "12306.cn", "zhihu.com",
	"iqiyi.com", "youku.com", "tudou.com", "mgtv.com",
	"360.cn", "so.com", "sogou.com", "csdn.net", "cnblogs.com",
	"gitee.com", "oschina.net", "ele.me", "didi.com", "didiglobal.com",
	"xunlei.com", "58.com", "autohome.com.cn", "people.com.cn",
	"xinhuanet.com", "cctv.com", "cnr.cn", "chinadaily.com.cn",
	"guancha.cn", "thepaper.cn", "caixin.com", "36kr.com", "huxiu.com",
	"wps.cn", "kingsoft.com", "liepin.com", "zhaopin.com", "51job.com",
	"amap.com", "douban.com", "huya.com", "douyu.com", "yy.com",
	"kugou.com", "kuwo.cn", "migu.cn", "ximalaya.com",
	"huaweicloud.com", "qcloud.com", "myqcloud.com", "baiducloud.com",
	"aliyuncdn.com", "kunlun.com", "bytedns.com",
}

type dnsResult struct {
	data  []byte
	err   error
	local bool
}

// localDNSTarget 返回本地解析应使用的服务器：
// 优先用网卡扫描得到的 DNS（通常是路由器），否则用原始目标（若本身在局域网）。
func (h *Handler) localDNSTarget(original netip.AddrPort) netip.AddrPort {
	if h.localDNS.IsValid() {
		return h.localDNS
	}
	if original.IsValid() && (h.isDirect(original.Addr()) || original.Addr().IsPrivate()) {
		return original
	}
	return netip.AddrPort{}
}

// resolveDNS 双查询竞速，带本地优先权。
//
// 本地与远端查询同时发出；返回一个可写回客户端的 DNS 响应。
func (h *Handler) resolveDNS(ctx context.Context, name string, original netip.AddrPort, query []byte) ([]byte, error) {
	// fake-IP：公网域名直接返回假地址，出站时再还原成域名。
	// .lan/.local 仍走本地 DNS，避免内网域名被假地址化。
	if h.fakeIP != nil && !isLocalName(name) {
		switch dnsQuestionType(query) {
		case 1, 255: // A / ANY
			if addr, ok := h.fakeIP.Lookup(name); ok {
				return buildFakeDNSResponse(query, []netip.Addr{addr}), nil
			}
		case 28: // AAAA：没有 v6 fake 地址，返回空 NOERROR
			return buildFakeDNSResponse(query, nil), nil
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	localTarget := h.localDNSTarget(original)
	localStarted := localTarget.IsValid()
	remoteStarted := h.dnsOverride.IsValid()
	if !localStarted && !remoteStarted {
		return nil, errors.New("dns: 没有可用的解析器")
	}

	results := make(chan dnsResult, 2)
	if localStarted {
		go func() {
			data, err := h.queryDNSDirectUDP(ctx, localTarget, query)
			results <- dnsResult{data: data, err: err, local: true}
		}()
	}
	if remoteStarted {
		go func() {
			data, err := h.dnsOverTCP(ctx, query)
			results <- dnsResult{data: data, err: err, local: false}
		}()
	}

	preferLocal := isLocalName(name) || isDomesticName(name)

	var (
		gotLocal, gotRemote   bool
		localData, remoteData []byte
		localErr, remoteErr   error
	)
	deadline := time.After(4 * time.Second)
	want := 0
	if localStarted {
		want++
	}
	if remoteStarted {
		want++
	}

	for got := 0; got < want; {
		select {
		case r := <-results:
			got++
			if r.local {
				gotLocal, localData, localErr = true, r.data, r.err
			} else {
				gotRemote, remoteData, remoteErr = true, r.data, r.err
			}
			if r.err != nil {
				continue
			}
			if r.local {
				// 本地优先：内网/国内域名，或返回私网地址，立即采用。
				if preferLocal || hasPrivateAnswer(r.data) {
					return r.data, nil
				}
				// 本地给的是公网地址且域名不“国内”：等远端的干净答案。
				continue
			}
			// 远端答案先到
			if preferLocal {
				// 本地优先：内网/国内域名必须等本地结果，不能被远端的
				// 空应答/公网答案抢跑（那正是国内解析被带偏的原因）。
				if gotLocal {
					if localErr == nil {
						return localData, nil
					}
					return r.data, nil
				}
				continue
			}
			// 其他域名：除非本地已有私网答案，否则采用远端干净答案。
			if gotLocal && localErr == nil && hasPrivateAnswer(localData) {
				return localData, nil
			}
			return r.data, nil
		case <-deadline:
			got = want // 超时，进入兜底
		}
	}

	// 两边都返回（或超时）后按优先级兜底。
	if gotRemote && remoteErr == nil {
		if gotLocal && localErr == nil && hasPrivateAnswer(localData) {
			return localData, nil
		}
		return remoteData, nil
	}
	if gotLocal && localErr == nil {
		return localData, nil
	}
	if gotRemote {
		return nil, remoteErr
	}
	if gotLocal {
		return nil, localErr
	}
	return nil, errors.New("dns: 查询超时")
}

// queryDNSDirectUDP 直接向局域网 DNS 发一条 UDP 查询。
// 这条路径不经过代理；局域网 /24 比 TUN 的 /1 更精确，天然直连。
func (h *Handler) queryDNSDirectUDP(ctx context.Context, target netip.AddrPort, query []byte) ([]byte, error) {
	d := net.Dialer{Timeout: 3 * time.Second}
	conn, err := d.DialContext(ctx, "udp", target.String())
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	buf := make([]byte, 65535)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, errors.New("dns: empty response")
	}
	return buf[:n], nil
}

// parseQName 从一条 DNS 查询里取出第一个问题的域名（小写、不含末尾点）。
func parseQName(msg []byte) (string, bool) {
	if len(msg) < 12 {
		return "", false
	}
	if binary.BigEndian.Uint16(msg[4:6]) == 0 { // QDCOUNT
		return "", false
	}
	var labels []string
	i := 12
	for i < len(msg) {
		l := int(msg[i])
		if l == 0 {
			break
		}
		if l&0xC0 != 0 { // 压缩指针不应出现在问题段
			return "", false
		}
		i++
		if l > 63 || i+l > len(msg) {
			return "", false
		}
		labels = append(labels, strings.ToLower(string(msg[i:i+l])))
		i += l
		if len(labels) > 32 {
			return "", false
		}
	}
	if len(labels) == 0 {
		return "", false
	}
	return strings.Join(labels, "."), true
}

func isLocalName(name string) bool {
	if !strings.Contains(name, ".") {
		return true // 单标签主机名（NAS、打印机、路由器后台）
	}
	for _, s := range localSuffixes {
		if matchSuffix(name, s) {
			return true
		}
	}
	return false
}

func isDomesticName(name string) bool {
	for _, s := range cnSuffixes {
		if matchSuffix(name, s) {
			return true
		}
	}
	for _, d := range cnDomains {
		if matchSuffix(name, d) {
			return true
		}
	}
	return false
}

func matchSuffix(name, suffix string) bool {
	return name == suffix || strings.HasSuffix(name, "."+suffix)
}

// hasPrivateAnswer 判断响应里是否含私网/回环/链路本地地址。
// 用于“局域网服务优先”：哪怕域名看起来像公网，本地 DNS 返回私网地址也应采用。
func hasPrivateAnswer(msg []byte) bool {
	for _, addr := range dnsAnswerAddrs(msg) {
		if addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() {
			return true
		}
	}
	return false
}

// dnsAnswerAddrs 提取 A/AAAA 记录里的地址（只做最小解析，跳过 CNAME 等）。
// dnsQuestionType 返回首条问题的 QTYPE。
func dnsQuestionType(msg []byte) uint16 {
	if len(msg) < 12 || binary.BigEndian.Uint16(msg[4:6]) == 0 {
		return 0
	}
	next, ok := skipDNSName(msg, 12)
	if !ok || next+4 > len(msg) {
		return 0
	}
	return binary.BigEndian.Uint16(msg[next : next+2])
}

// buildFakeDNSResponse 构造 fake-IP / 空 AAAA 的响应。
func buildFakeDNSResponse(query []byte, addrs []netip.Addr) []byte {
	if len(query) < 12 {
		return nil
	}
	qd := binary.BigEndian.Uint16(query[4:6])
	if qd == 0 {
		return nil
	}
	next, ok := skipDNSName(query, 12)
	if !ok || next+4 > len(query) {
		return nil
	}
	qEnd := next + 4

	msg := make([]byte, 12)
	copy(msg[0:2], query[0:2])
	binary.BigEndian.PutUint16(msg[2:4], 0x8180) // QR + RD + RA
	binary.BigEndian.PutUint16(msg[4:6], 1)
	binary.BigEndian.PutUint16(msg[6:8], uint16(len(addrs)))
	binary.BigEndian.PutUint16(msg[8:10], 0)
	binary.BigEndian.PutUint16(msg[10:12], 0)
	msg = append(msg, query[12:qEnd]...)

	for _, a := range addrs {
		msg = append(msg, 0xC0, 0x0C)
		if a.Is4() {
			msg = append(msg, 0, 1, 0, 1)
			msg = append(msg, 0, 0, 0, 60)
			msg = append(msg, 0, 4)
			b := a.As4()
			msg = append(msg, b[:]...)
		} else {
			msg = append(msg, 0, 28, 0, 1)
			msg = append(msg, 0, 0, 0, 60)
			msg = append(msg, 0, 16)
			b := a.As16()
			msg = append(msg, b[:]...)
		}
	}
	return msg
}

// dnsAnswerAddrs 从响应中提取 A/AAAA 地址。
func dnsAnswerAddrs(msg []byte) []netip.Addr {
	if len(msg) < 12 {
		return nil
	}
	qd := int(binary.BigEndian.Uint16(msg[4:6]))
	an := int(binary.BigEndian.Uint16(msg[6:8]))
	if qd < 0 || an <= 0 {
		return nil
	}
	off := 12
	for i := 0; i < qd; i++ {
		next, ok := skipDNSName(msg, off)
		if !ok {
			return nil
		}
		off = next + 4 // QTYPE + QCLASS
		if off > len(msg) {
			return nil
		}
	}

	var out []netip.Addr
	for i := 0; i < an; i++ {
		next, ok := skipDNSName(msg, off)
		if !ok {
			return out
		}
		off = next
		if off+10 > len(msg) {
			return out
		}
		typ := binary.BigEndian.Uint16(msg[off : off+2])
		off += 8 // type(2) + class(2) + ttl(4)
		rdlen := int(binary.BigEndian.Uint16(msg[off : off+2]))
		off += 2
		if off+rdlen > len(msg) {
			return out
		}
		switch {
		case typ == 1 && rdlen == 4:
			var b [4]byte
			copy(b[:], msg[off:off+4])
			out = append(out, netip.AddrFrom4(b))
		case typ == 28 && rdlen == 16:
			var b [16]byte
			copy(b[:], msg[off:off+16])
			out = append(out, netip.AddrFrom16(b))
		}
		off += rdlen
	}
	return out
}

// skipDNSName 跳过一个可能带压缩指针的域名，返回其后的偏移。
func skipDNSName(msg []byte, off int) (int, bool) {
	for off < len(msg) {
		l := int(msg[off])
		if l == 0 {
			return off + 1, true
		}
		if l&0xC0 == 0xC0 {
			if off+2 > len(msg) {
				return 0, false
			}
			return off + 2, true
		}
		if l > 63 || off+1+l > len(msg) {
			return 0, false
		}
		off += 1 + l
	}
	return 0, false
}
