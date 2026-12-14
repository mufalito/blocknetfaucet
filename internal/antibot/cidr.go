package antibot

import (
	"encoding/binary"
	"math/big"
	"net/netip"
	"sort"
	"strings"
)

type v4Range struct {
	start uint32
	end   uint32
}

type u128 struct {
	hi uint64
	lo uint64
}

func u128Less(a, b u128) bool {
	if a.hi != b.hi {
		return a.hi < b.hi
	}
	return a.lo < b.lo
}

func u128AddOne(a u128) (u128, bool) {
	if a.lo == ^uint64(0) {
		if a.hi == ^uint64(0) {
			return a, false // overflow
		}
		return u128{hi: a.hi + 1, lo: 0}, true
	}
	return u128{hi: a.hi, lo: a.lo + 1}, true
}

func addrToU128(a netip.Addr) u128 {
	b := a.As16()
	return u128{
		hi: binary.BigEndian.Uint64(b[:8]),
		lo: binary.BigEndian.Uint64(b[8:]),
	}
}

func addrToV4(a netip.Addr) uint32 {
	b := a.As4()
	return binary.BigEndian.Uint32(b[:])
}

type v6Range struct {
	start u128
	end   u128
}

// RangeSet stores collapsed, non-overlapping IPv4 and IPv6 ranges for O(log N)
// binary-search membership lookup with zero per-lookup allocations.
type RangeSet struct {
	v4 []v4Range
	v6 []v6Range
}

func NewRangeSet() *RangeSet {
	return &RangeSet{}
}

// AddPrefix adds a netip.Prefix to the set (call Build before lookups).
func (rs *RangeSet) AddPrefix(p netip.Prefix) {
	p = p.Masked()
	if !p.IsValid() {
		return
	}
	addr := p.Addr().Unmap()
	bits := p.Bits()
	if addr.Is4() {
		start := addrToV4(addr)
		var mask uint32
		if bits == 0 {
			mask = ^uint32(0)
		} else if bits < 32 {
			mask = (uint32(1) << (32 - bits)) - 1
		}
		rs.v4 = append(rs.v4, v4Range{start: start, end: start | mask})
		return
	}
	start := addrToU128(addr)
	end := start
	rem := 128 - bits
	if rem >= 64 {
		end.lo = ^uint64(0)
		hiRem := rem - 64
		if hiRem >= 64 {
			end.hi = ^uint64(0)
		} else if hiRem > 0 {
			end.hi |= (uint64(1) << hiRem) - 1
		}
	} else if rem > 0 {
		end.lo |= (uint64(1) << rem) - 1
	}
	rs.v6 = append(rs.v6, v6Range{start: start, end: end})
}

// AddCIDR parses a CIDR or bare IP string and adds it.
func (rs *RangeSet) AddCIDR(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "#") {
		return false
	}
	if p, err := netip.ParsePrefix(s); err == nil {
		rs.AddPrefix(p)
		return true
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		addr = addr.Unmap()
		if addr.Is4() {
			rs.AddPrefix(netip.PrefixFrom(addr, 32))
		} else {
			rs.AddPrefix(netip.PrefixFrom(addr, 128))
		}
		return true
	}
	return false
}

// Build sorts and collapses all overlapping or adjacent IPv4 and IPv6 ranges.
func (rs *RangeSet) Build() {
	if len(rs.v4) > 1 {
		sort.Slice(rs.v4, func(i, j int) bool {
			if rs.v4[i].start != rs.v4[j].start {
				return rs.v4[i].start < rs.v4[j].start
			}
			return rs.v4[i].end < rs.v4[j].end
		})
		merged := rs.v4[:0]
		cur := rs.v4[0]
		for _, r := range rs.v4[1:] {
			if r.start <= cur.end || (cur.end < ^uint32(0) && r.start == cur.end+1) {
				if r.end > cur.end {
					cur.end = r.end
				}
			} else {
				merged = append(merged, cur)
				cur = r
			}
		}
		rs.v4 = append(merged, cur)
	}

	if len(rs.v6) > 1 {
		sort.Slice(rs.v6, func(i, j int) bool {
			if rs.v6[i].start != rs.v6[j].start {
				return u128Less(rs.v6[i].start, rs.v6[j].start)
			}
			return u128Less(rs.v6[i].end, rs.v6[j].end)
		})
		merged := rs.v6[:0]
		cur := rs.v6[0]
		for _, r := range rs.v6[1:] {
			next, ok := u128AddOne(cur.end)
			if !u128Less(cur.end, r.start) || (ok && r.start == next) {
				if u128Less(cur.end, r.end) {
					cur.end = r.end
				}
			} else {
				merged = append(merged, cur)
				cur = r
			}
		}
		rs.v6 = append(merged, cur)
	}
}

// Len returns the number of collapsed IPv4 + IPv6 intervals.
func (rs *RangeSet) Len() int {
	if rs == nil {
		return 0
	}
	return len(rs.v4) + len(rs.v6)
}

// Contains performs an O(log N) binary-search lookup.
func (rs *RangeSet) Contains(addr netip.Addr) bool {
	if rs == nil || !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.Is4() {
		if len(rs.v4) == 0 {
			return false
		}
		v := addrToV4(addr)
		idx := sort.Search(len(rs.v4), func(i int) bool { return rs.v4[i].end >= v })
		return idx < len(rs.v4) && rs.v4[idx].start <= v
	}
	if len(rs.v6) == 0 {
		return false
	}
	v := addrToU128(addr)
	idx := sort.Search(len(rs.v6), func(i int) bool { return !u128Less(rs.v6[i].end, v) })
	return idx < len(rs.v6) && !u128Less(v, rs.v6[idx].start)
}

// --- IP2Proxy PX11 LITE Typed Range Set ---

type pxV4Range struct {
	start     uint32
	end       uint32
	proxyType string
}

type pxV6Range struct {
	start     u128
	end       u128
	proxyType string
}

type ProxyRangeSet struct {
	v4 []pxV4Range
	v6 []pxV6Range
}

func NewProxyRangeSet() *ProxyRangeSet {
	return &ProxyRangeSet{}
}

func (ps *ProxyRangeSet) Add(from, to netip.Addr, proxyType string) {
	if !from.IsValid() || !to.IsValid() || proxyType == "" || proxyType == "-" {
		return
	}
	from = from.Unmap()
	to = to.Unmap()
	pt := strings.ToUpper(strings.TrimSpace(proxyType))
	if from.Is4() && to.Is4() {
		s, e := addrToV4(from), addrToV4(to)
		if s <= e {
			ps.v4 = append(ps.v4, pxV4Range{start: s, end: e, proxyType: pt})
		}
		return
	}
	s, e := addrToU128(from), addrToU128(to)
	if !u128Less(e, s) {
		ps.v6 = append(ps.v6, pxV6Range{start: s, end: e, proxyType: pt})
	}
}

func (ps *ProxyRangeSet) Build() {
	sort.Slice(ps.v4, func(i, j int) bool { return ps.v4[i].start < ps.v4[j].start })
	sort.Slice(ps.v6, func(i, j int) bool { return u128Less(ps.v6[i].start, ps.v6[j].start) })
}

func (ps *ProxyRangeSet) Len() int {
	if ps == nil {
		return 0
	}
	return len(ps.v4) + len(ps.v6)
}

func (ps *ProxyRangeSet) Lookup(addr netip.Addr) (string, bool) {
	if ps == nil || !addr.IsValid() {
		return "", false
	}
	addr = addr.Unmap()
	if addr.Is4() {
		if len(ps.v4) == 0 {
			return "", false
		}
		v := addrToV4(addr)
		idx := sort.Search(len(ps.v4), func(i int) bool { return ps.v4[i].end >= v })
		if idx < len(ps.v4) && ps.v4[idx].start <= v {
			return ps.v4[idx].proxyType, true
		}
		return "", false
	}
	if len(ps.v6) == 0 {
		return "", false
	}
	v := addrToU128(addr)
	idx := sort.Search(len(ps.v6), func(i int) bool { return !u128Less(ps.v6[i].end, v) })
	if idx < len(ps.v6) && !u128Less(v, ps.v6[idx].start) {
		return ps.v6[idx].proxyType, true
	}
	return "", false
}

// ParseDecimalIP parses an IP2Location integer IP string (uint32 for IPv4 or
// uint128 for IPv6) or a standard dotted/colon IP string into netip.Addr.
func ParseDecimalIP(raw string) (netip.Addr, bool) {
	s := strings.TrimSpace(strings.Trim(raw, `"`))
	if s == "" {
		return netip.Addr{}, false
	}
	if strings.ContainsAny(s, ".:") {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			return netip.Addr{}, false
		}
		return addr.Unmap(), true
	}
	n, ok := new(big.Int).SetString(s, 10)
	if !ok || n.Sign() < 0 {
		return netip.Addr{}, false
	}
	if n.BitLen() <= 32 {
		v := uint32(n.Uint64())
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], v)
		return netip.AddrFrom4(b), true
	}
	if n.BitLen() <= 128 {
		var b [16]byte
		nb := n.Bytes()
		copy(b[16-len(nb):], nb)
		return netip.AddrFrom16(b).Unmap(), true
	}
	return netip.Addr{}, false
}
