package tailsplit

import (
	"net/netip"
	"slices"
	"strconv"
)

// Global's local-network exception (rules.global_lan_direct) routes these
// destinations directly. Tailnet and TailSplit's own TUN prefixes are carved
// out so they always stay inside the selected exit's path.
var (
	lanDirectRanges = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("255.255.255.255/32"),
		netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("ff00::/8"),
	}
	lanDirectHoles = []netip.Prefix{
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("fd7a:115c:a1e0::/48"),
		tunIPv4.Masked(),
		tunIPv6.Masked(),
	}
	// Link-local, multicast and broadcast destinations never belong to a
	// Tailnet service, so the OS sends them straight to the physical
	// interface. Private unicast stays in the TUN, where Tailnet domain rules
	// (including tailscale.domains answers in private ranges) run first.
	lanBypassPrefixes = []string{
		"169.254.0.0/16", "224.0.0.0/4", "255.255.255.255/32", "fe80::/10", "ff00::/8",
	}
	// Names that only a local network's resolver can answer. Tailnet MagicDNS
	// and custom-domain rules precede these and keep their own owners.
	lanDirectSuffixes = []string{"lan", "home.arpa", "local", "localdomain", "internal"}
)

// lanReverseZones are the PTR zones for the private IPv4 ranges above.
func lanReverseZones() []string {
	zones := []string{"10.in-addr.arpa"}
	for octet := 16; octet <= 31; octet++ {
		zones = append(zones, strconv.Itoa(octet)+".172.in-addr.arpa")
	}
	return append(zones, "168.192.in-addr.arpa", "254.169.in-addr.arpa")
}

// lanDirectPrefixes returns the sorted, non-overlapping local-network set,
// carving out Tailnet, TailSplit's TUN prefixes, and any extraHoles.
func lanDirectPrefixes(extraHoles ...netip.Prefix) []netip.Prefix {
	result := slices.Clone(lanDirectRanges)
	holes := make([]netip.Prefix, 0, len(lanDirectHoles)+len(extraHoles))
	holes = append(holes, lanDirectHoles...)
	holes = append(holes, extraHoles...)
	for _, hole := range holes {
		var next []netip.Prefix
		for _, prefix := range result {
			next = append(next, subtractPrefix(prefix, hole)...)
		}
		result = next
	}
	slices.SortFunc(result, func(a, b netip.Prefix) int {
		if a.Addr().Is4() != b.Addr().Is4() {
			if a.Addr().Is4() {
				return -1
			}
			return 1
		}
		return a.Addr().Compare(b.Addr())
	})
	return result
}

// subtractPrefix returns prefix minus hole as the fewest covering prefixes.
func subtractPrefix(prefix, hole netip.Prefix) []netip.Prefix {
	if !prefix.Overlaps(hole) {
		return []netip.Prefix{prefix}
	}
	if hole.Bits() <= prefix.Bits() {
		return nil // The hole covers the whole prefix.
	}
	bits := prefix.Bits() + 1
	low := netip.PrefixFrom(prefix.Addr(), bits)
	high := netip.PrefixFrom(lastAddr(low).Next(), bits)
	return append(subtractPrefix(low, hole), subtractPrefix(high, hole)...)
}

func lastAddr(prefix netip.Prefix) netip.Addr {
	bytes := prefix.Masked().Addr().AsSlice()
	for index := range bytes {
		host := prefix.Bits() - index*8
		switch {
		case host <= 0:
			bytes[index] = 0xff
		case host < 8:
			bytes[index] |= 0xff >> host
		}
	}
	addr, _ := netip.AddrFromSlice(bytes)
	return addr
}

func prefixStrings(prefixes []netip.Prefix) []string {
	result := make([]string, len(prefixes))
	for index, prefix := range prefixes {
		result[index] = prefix.String()
	}
	return result
}
