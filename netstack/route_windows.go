//go:build windows

package netstack

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"proxy-auto-tun/platform"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	afUnspec    = 0
	routeAfInet = 2
	afInet6     = 23

	mibIPProtoNetMgmt = 3
	noError           = 0
)

var (
	routeModIPHelper = windows.NewLazySystemDLL("iphlpapi.dll")

	procGetBestRoute2               = routeModIPHelper.NewProc("GetBestRoute2")
	procGetIpForwardTable2          = routeModIPHelper.NewProc("GetIpForwardTable2")
	procFreeMibTable                = routeModIPHelper.NewProc("FreeMibTable")
	procCreateIpForwardEntry2       = routeModIPHelper.NewProc("CreateIpForwardEntry2")
	procDeleteIpForwardEntry2       = routeModIPHelper.NewProc("DeleteIpForwardEntry2")
	procInitializeIpForwardEntry    = routeModIPHelper.NewProc("InitializeIpForwardEntry")
	procConvertInterfaceAliasToLuid = routeModIPHelper.NewProc("ConvertInterfaceAliasToLuid")
	procConvertInterfaceLuidToIndex = routeModIPHelper.NewProc("ConvertInterfaceLuidToIndex")
)

// rawSockaddrInet 对应 C 语言里的 SOCKADDR_INET 联合体（28 字节）。
//
// v4: family(0..2) port(2..4) addr(4..8)
// v6: family(0..2) port(2..4) flowinfo(4..8) addr(8..24) scope(24..28)
type rawSockaddrInet [28]byte

func sockaddrFromAddr(addr netip.Addr) rawSockaddrInet {
	var sa rawSockaddrInet
	if !addr.IsValid() {
		return sa
	}
	if addr.Is4() {
		binary.LittleEndian.PutUint16(sa[0:2], routeAfInet)
		copy(sa[4:8], addr.AsSlice())
		return sa
	}
	binary.LittleEndian.PutUint16(sa[0:2], afInet6)
	copy(sa[8:24], addr.AsSlice())
	return sa
}

func (sa rawSockaddrInet) toAddr() netip.Addr {
	switch binary.LittleEndian.Uint16(sa[0:2]) {
	case routeAfInet:
		var b [4]byte
		copy(b[:], sa[4:8])
		return netip.AddrFrom4(b)
	case afInet6:
		var b [16]byte
		copy(b[:], sa[8:24])
		return netip.AddrFrom16(b)
	default:
		return netip.Addr{}
	}
}

// ipAddressPrefix 对应 IP_ADDRESS_PREFIX（32 字节）。
type ipAddressPrefix struct {
	Sockaddr     rawSockaddrInet
	PrefixLength uint8
	_            [3]byte
}

func prefixFromNetip(p netip.Prefix) ipAddressPrefix {
	return ipAddressPrefix{Sockaddr: sockaddrFromAddr(p.Addr()), PrefixLength: uint8(p.Bits())}
}

// mibIPforwardRow2 对应 MIB_IPFORWARD_ROW2（104 字节）。
type mibIPforwardRow2 struct {
	InterfaceLuid     uint64
	InterfaceIndex    uint32
	DestinationPrefix ipAddressPrefix
	NextHop           rawSockaddrInet
	SitePrefixLength  uint8
	_                 [3]byte
	ValidLifetime     uint32
	PreferredLifetime uint32
	Metric            uint32
	Protocol          uint32
	Loopback          uint8
	AutoconfigureAddr uint8
	Publish           uint8
	Immortal          uint8
	Age               uint32
	Flags             uint32
}

// mibIPforwardTable2 对应 MIB_IPFORWARD_TABLE2 的头部 + 变长数组。
type mibIPforwardTable2 struct {
	NumEntries uint32
	_          [4]byte
	Table      [1]mibIPforwardRow2
}

// routeError 保留 Win32 错误码，便于上层区分"已存在"这类可忽略的失败。
type routeError struct {
	name string
	code uint32
}

func (e *routeError) Error() string {
	switch e.code {
	case 5:
		return e.name + ": access denied (需要管理员权限)"
	case 87:
		return e.name + ": invalid parameter (路由参数不合法)"
	case 1168:
		return e.name + ": element not found"
	case 5010:
		return e.name + ": object already exists"
	default:
		return fmt.Sprintf("%s: failed with code %d", e.name, e.code)
	}
}

func netioErr(name string, code uintptr) error {
	return &routeError{name: name, code: uint32(code)}
}

func isErrCode(err error, code uint32) bool {
	var re *routeError
	return errors.As(err, &re) && re.code == code
}

func luidByAlias(alias string) (uint64, uint32, error) {
	name, err := windows.UTF16PtrFromString(alias)
	if err != nil {
		return 0, 0, err
	}
	var luid uint64
	if code, _, _ := procConvertInterfaceAliasToLuid.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&luid))); code != noError {
		return 0, 0, netioErr("ConvertInterfaceAliasToLuid("+alias+")", code)
	}
	var idx uint32
	if code, _, _ := procConvertInterfaceLuidToIndex.Call(uintptr(unsafe.Pointer(&luid)), uintptr(unsafe.Pointer(&idx))); code != noError {
		return 0, 0, netioErr("ConvertInterfaceLuidToIndex", code)
	}
	return luid, idx, nil
}

// bestRoute 查询访问 dst 时系统当前使用的最优路由（即物理出口）。
func bestRoute(dst netip.Addr) (luid uint64, ifIndex uint32, nextHop netip.Addr, err error) {
	dest := sockaddrFromAddr(dst)
	var row mibIPforwardRow2
	var bestSource rawSockaddrInet

	code, _, _ := procGetBestRoute2.Call(
		0, 0, 0,
		uintptr(unsafe.Pointer(&dest)),
		0,
		uintptr(unsafe.Pointer(&row)),
		uintptr(unsafe.Pointer(&bestSource)),
	)
	if code != noError {
		return 0, 0, netip.Addr{}, netioErr("GetBestRoute2", code)
	}
	return row.InterfaceLuid, row.InterfaceIndex, row.NextHop.toAddr(), nil
}

// zeroSockaddr 构造"同族零地址"，用于 on-link 路由的下一跳。
//
// 这里必须显式写 AF_INET：CreateIpForwardEntry2 不接受 family=AF_UNSPEC
// 的下一跳（会返回 ERROR_INVALID_PARAMETER），而 InitializeIpForwardEntry
// 留下的是全零结构，直接提交会失败。
func zeroSockaddr(v4 bool) rawSockaddrInet {
	var sa rawSockaddrInet
	if v4 {
		binary.LittleEndian.PutUint16(sa[0:2], routeAfInet)
	} else {
		binary.LittleEndian.PutUint16(sa[0:2], afInet6)
	}
	return sa
}

// addRoute 新增一条路由。nextHop 为空表示 on-link（下一跳由接口自身决定）。
func addRoute(prefix netip.Prefix, nextHop netip.Addr, luid uint64, ifIndex uint32, metric uint32) error {
	var row mibIPforwardRow2
	procInitializeIpForwardEntry.Call(uintptr(unsafe.Pointer(&row)))

	row.InterfaceLuid = luid
	row.InterfaceIndex = ifIndex
	row.DestinationPrefix = prefixFromNetip(prefix)
	if nextHop.IsValid() && !nextHop.IsUnspecified() {
		row.NextHop = sockaddrFromAddr(nextHop)
	} else {
		row.NextHop = zeroSockaddr(prefix.Addr().Is4())
	}
	row.Metric = metric
	row.Protocol = mibIPProtoNetMgmt

	code, _, _ := procCreateIpForwardEntry2.Call(uintptr(unsafe.Pointer(&row)))
	if code != noError {
		return netioErr("CreateIpForwardEntry2("+prefix.String()+")", code)
	}
	return nil
}

func deleteEntry(row *mibIPforwardRow2) error {
	code, _, _ := procDeleteIpForwardEntry2.Call(uintptr(unsafe.Pointer(row)))
	if code != noError && uint32(code) != 1168 {
		return netioErr("DeleteIpForwardEntry2", code)
	}
	return nil
}

// eachForwardRow 遍历系统 IPv4/IPv6 转发表。
func eachForwardRow(fn func(row *mibIPforwardRow2) bool) error {
	var table *mibIPforwardTable2
	code, _, _ := procGetIpForwardTable2.Call(uintptr(afUnspec), uintptr(unsafe.Pointer(&table)))
	if code != noError {
		return netioErr("GetIpForwardTable2", code)
	}
	if table == nil {
		return nil
	}
	defer procFreeMibTable.Call(uintptr(unsafe.Pointer(table)))

	rows := unsafe.Slice((*mibIPforwardRow2)(unsafe.Pointer(&table.Table[0])), int(table.NumEntries))
	for i := range rows {
		if !fn(&rows[i]) {
			return nil
		}
	}
	return nil
}

func rowPrefix(row *mibIPforwardRow2) netip.Prefix {
	addr := row.DestinationPrefix.Sockaddr.toAddr()
	if !addr.IsValid() {
		return netip.Prefix{}
	}
	bits := int(row.DestinationPrefix.PrefixLength)
	if bits > addr.BitLen() {
		return netip.Prefix{}
	}
	return netip.PrefixFrom(addr, bits)
}

// deleteRoutesOnLuid 删除指定接口上、目标前缀匹配的所有路由。
func deleteRoutesOnLuid(prefixes []netip.Prefix, luid uint64) error {
	want := make(map[netip.Prefix]struct{}, len(prefixes))
	for _, p := range prefixes {
		want[p.Masked()] = struct{}{}
	}
	var errs []error
	err := eachForwardRow(func(row *mibIPforwardRow2) bool {
		if luid != 0 && row.InterfaceLuid != luid {
			return true
		}
		if _, ok := want[rowPrefix(row).Masked()]; !ok {
			return true
		}
		if err := deleteEntry(row); err != nil {
			errs = append(errs, err)
		}
		return true
	})
	if err != nil {
		return err
	}
	return errors.Join(errs...)
}

// CleanupTunInterface 删除指定网卡上的全部路由，供看门狗进程兜底使用。
func CleanupTunInterface(name string) error {
	luid, _, err := luidByAlias(name)
	if err != nil {
		return err
	}
	var errs []error
	err = eachForwardRow(func(row *mibIPforwardRow2) bool {
		if row.InterfaceLuid != luid {
			return true
		}
		if err := deleteEntry(row); err != nil {
			errs = append(errs, err)
		}
		return true
	})
	if err != nil {
		return err
	}
	return errors.Join(errs...)
}

type windowsManager struct {
	cfg RouteConfig
	log *platform.Logger

	mu        sync.Mutex
	tunLuid   uint64
	tunIfIdx  uint32
	physLuid  uint64
	physIfIdx uint32
	physNext  netip.Addr
	added     []netip.Prefix
	excludes  map[netip.Prefix]excludeEntry
	active    bool
}

// excludeEntry 记录一条直连排除路由的来历。
//
// added=false 表示系统本来就有这条路由（例如网卡自己的 on-link 网段），
// 我们只是"认得它"，撤销时绝不能删——删了就等于把用户的局域网路由抹掉。
type excludeEntry struct {
	prefix  netip.Prefix
	luid    uint64
	ifIndex uint32
	nextHop netip.Addr
	added   bool
}

// New 创建 Windows 路由管理器。
func NewRouteManager(cfg RouteConfig) (RouteManager, error) {
	m := &windowsManager{cfg: cfg, log: cfg.Logger, excludes: make(map[netip.Prefix]excludeEntry)}

	// 网卡刚创建时，别名到 LUID 的映射可能有短暂延迟，重试几次。
	deadline := time.Now().Add(10 * time.Second)
	for {
		luid, idx, err := luidByAlias(cfg.TunName)
		if err == nil {
			m.tunLuid, m.tunIfIdx = luid, idx
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("route: 找不到 TUN 网卡 %q: %w", cfg.TunName, err)
		}
		time.Sleep(200 * time.Millisecond)
	}

	// 记录"物理世界"的默认出口，用于排除代理服务器自身。
	probe := netip.MustParseAddr("1.1.1.1")
	luid, idx, next, err := bestRoute(probe)
	if err != nil {
		return nil, fmt.Errorf("route: 无法确定默认网关: %w", err)
	}
	m.physLuid, m.physIfIdx, m.physNext = luid, idx, next
	if m.log != nil {
		m.log.Infof("路由: TUN=%s(luid=%d,if=%d) 物理出口=%d(luid=%d,网关=%s)",
			cfg.TunName, m.tunLuid, m.tunIfIdx, m.physIfIdx, m.physLuid, next)
	}
	return m, nil
}

func (m *windowsManager) Describe() string {
	return fmt.Sprintf("windows routes (tun luid=%d, physical luid=%d, gw=%s)", m.tunLuid, m.physLuid, m.physNext)
}

func (m *windowsManager) Activate() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active {
		return nil
	}

	prefixes := []netip.Prefix{PrefixIPv4Low, PrefixIPv4High}
	if m.cfg.HijackIPv6 {
		prefixes = append(prefixes, PrefixIPv6Low, PrefixIPv6High)
	}
	prefixes = append(prefixes, m.cfg.TunRoutes...)

	// 先排除代理服务器与局域网：避免代理自身被劫持导致环路，
	// 也保证访问路由器/NAS/打印机时绝不进代理。
	for _, p := range m.cfg.ExcludePrefixes {
		if err := m.addExcludePrefixLocked(p); err != nil && m.log != nil {
			m.log.Warnf("路由: 排除 %s 失败: %v", p, err)
		}
	}

	// 幂等：清掉上次异常退出可能残留的同前缀路由。
	_ = deleteRoutesOnLuid(prefixes, m.tunLuid)

	var added []netip.Prefix
	for _, p := range prefixes {
		// on-link：下一跳留空，由 TUN 接口自身承接。
		if err := addRoute(p, netip.Addr{}, m.tunLuid, m.tunIfIdx, 1); err != nil {
			for _, q := range added {
				_ = deleteRoutesOnLuid([]netip.Prefix{q}, m.tunLuid)
			}
			return err
		}
		added = append(added, p)
	}

	m.added = added
	m.active = true
	if m.log != nil {
		m.log.Infof("路由: 已劫持全部流量 -> %s", m.cfg.TunName)
	}
	return nil
}

func (m *windowsManager) Deactivate() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active {
		return nil
	}

	var errs []error
	if err := deleteRoutesOnLuid(m.added, m.tunLuid); err != nil {
		errs = append(errs, err)
	}
	m.added = nil

	// 排除路由只删除"我们自己加的"，系统原有的局域网路由原样保留。
	for p, entry := range m.excludes {
		if entry.added {
			if err := deleteRoutesOnLuid([]netip.Prefix{p}, entry.luid); err != nil {
				errs = append(errs, err)
			}
		}
		delete(m.excludes, p)
	}

	m.active = false
	if m.log != nil {
		if len(errs) > 0 {
			m.log.Warnf("路由: 撤销完成但有错误: %v", errors.Join(errs...))
		} else {
			m.log.Infof("路由: 已恢复系统默认路由（直连模式）")
		}
	}
	return errors.Join(errs...)
}

func (m *windowsManager) AddTunRoute(prefix netip.Prefix) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !prefix.IsValid() {
		return nil
	}
	prefix = prefix.Masked()
	if err := addRoute(prefix, netip.Addr{}, m.tunLuid, m.tunIfIdx, 0); err != nil {
		return err
	}
	m.added = append(m.added, prefix)
	return nil
}

func (m *windowsManager) AddExclude(addr netip.Addr) error {
	if !addr.IsValid() {
		return nil
	}
	return m.AddExcludePrefix(netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen()))
}

func (m *windowsManager) AddExcludePrefix(prefix netip.Prefix) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.addExcludePrefixLocked(prefix)
}

// addExcludePrefixLocked 让某个网段始终走物理网卡。
func (m *windowsManager) addExcludePrefixLocked(prefix netip.Prefix) error {
	if !prefix.IsValid() {
		return nil
	}
	prefix = prefix.Masked()

	addr := prefix.Addr()
	if addr.IsLoopback() {
		// 回环由系统专门保护，写入路由表反而会破坏本地回环。
		if m.log != nil {
			m.log.Infof("路由: %s 属于本地回环，由系统接管，不写入路由表", prefix)
		}
		return nil
	}
	if !addr.Is4() {
		// IPv6 排除交给策略层（JudgeFlow），这里不碰 v6 路由表。
		return nil
	}
	if _, ok := m.excludes[prefix]; ok {
		return nil
	}

	// 系统已经有同前缀的直连路由：保持原样。这是最常见的路径——
	// Windows 本来就会为每块网卡生成 on-link 网段路由，它比 /1 更精确，
	// 已经天然把我们排除掉了。
	if row, ok := m.systemRouteFor(prefix); ok {
		m.excludes[prefix] = excludeEntry{
			prefix:  prefix,
			luid:    row.InterfaceLuid,
			ifIndex: row.InterfaceIndex,
			nextHop: row.NextHop.toAddr(),
			added:   false,
		}
		if m.log != nil {
			m.log.Infof("路由: %s 已有直连路由（接口 %d），直接沿用", prefix, row.InterfaceIndex)
		}
		return nil
	}

	luid, ifIndex, nextHop := m.physLuid, m.physIfIdx, m.physNext
	// 多网卡时用系统自己的最优路由，比"默认网关"更准确；
	// 已被劫持时 bestRoute 会指向 TUN，这时回落到物理出口。
	if l, i, n, err := bestRoute(addr); err == nil && l != 0 && l != m.tunLuid {
		luid, ifIndex, nextHop = l, i, n
	}

	if err := addRoute(prefix, nextHop, luid, ifIndex, 0); err != nil {
		if isErrCode(err, 5010) {
			// 并发/残留导致已存在，视为成功，但不标记为"我们加的"。
			m.excludes[prefix] = excludeEntry{prefix: prefix, luid: luid, ifIndex: ifIndex, nextHop: nextHop}
			return nil
		}
		return err
	}

	m.excludes[prefix] = excludeEntry{
		prefix:  prefix,
		luid:    luid,
		ifIndex: ifIndex,
		nextHop: nextHop,
		added:   true,
	}
	if m.log != nil {
		if nextHop.IsValid() {
			m.log.Infof("路由: 直连网段 %s -> 接口 %d（下一跳 %s）", prefix, ifIndex, nextHop)
		} else {
			m.log.Infof("路由: 直连网段 %s -> 接口 %d（on-link）", prefix, ifIndex)
		}
	}
	return nil
}

// systemRouteFor 找一条系统已有的、同前缀且不在 TUN 上的路由。
func (m *windowsManager) systemRouteFor(prefix netip.Prefix) (mibIPforwardRow2, bool) {
	var found mibIPforwardRow2
	var ok bool
	_ = eachForwardRow(func(row *mibIPforwardRow2) bool {
		if row.InterfaceLuid == m.tunLuid {
			return true
		}
		if rowPrefix(row).Masked() != prefix.Masked() {
			return true
		}
		found = *row
		ok = true
		return false
	})
	return found, ok
}

func (m *windowsManager) Close() error { return m.Deactivate() }

var _ RouteManager = (*windowsManager)(nil)
