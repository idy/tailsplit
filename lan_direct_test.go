package tailsplit

import (
	"context"
	"encoding/json"
	"net/netip"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/sagernet/sing-box/option"
	singtun "github.com/sagernet/sing-tun"
)

func TestLANDirectPrefixesCarveTailnetAndTUN(t *testing.T) {
	prefixes := lanDirectPrefixes()
	contains := func(text string) bool {
		addr := netip.MustParseAddr(text)
		for _, prefix := range prefixes {
			if prefix.Contains(addr) {
				return true
			}
		}
		return false
	}
	for _, local := range []string{
		"10.1.2.3", "172.16.0.1", "172.31.255.4", "172.31.254.1", "192.168.1.1", "169.254.10.20",
		"224.0.0.251", "239.255.255.250", "255.255.255.255", "fd12::1", "fe80::1", "ff02::fb",
		"fd7a:115c:a1e1::1", "fd74:6169:6c73::4",
	} {
		if !contains(local) {
			t.Errorf("local destination %s is not direct", local)
		}
	}
	for _, remote := range []string{
		"100.64.0.1", "100.100.100.100", "100.101.0.11", "fd7a:115c:a1e0::5", "fd7a:115c:a1e0:ffff::1",
		"172.31.255.0", "172.31.255.1", "172.31.255.2", "172.31.255.3",
		"fd74:6169:6c73::1", "fd74:6169:6c73::2", "8.8.8.8", "198.18.0.1", "2001:2::1", "2606:4700::1111",
	} {
		if contains(remote) {
			t.Errorf("%s bypasses the Global exit or TailSplit's TUN", remote)
		}
	}
	for index, prefix := range prefixes {
		if prefix != prefix.Masked() {
			t.Errorf("non-canonical prefix %s", prefix)
		}
		for _, other := range prefixes[index+1:] {
			if prefix.Overlaps(other) {
				t.Errorf("overlapping prefixes %s and %s", prefix, other)
			}
		}
	}
	if zones := lanReverseZones(); len(zones) != 19 || zones[1] != "16.172.in-addr.arpa" || zones[16] != "31.172.in-addr.arpa" {
		t.Fatalf("unexpected reverse zones: %v", zones)
	}
}

func TestSubtractPrefixCoversExactlyTheRemainder(t *testing.T) {
	got := prefixStrings(subtractPrefix(netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("10.128.0.0/9")))
	if !reflect.DeepEqual(got, []string{"10.0.0.0/9"}) {
		t.Fatal(got)
	}
	got = prefixStrings(subtractPrefix(netip.MustParsePrefix("192.168.0.0/30"), netip.MustParsePrefix("192.168.0.1/32")))
	if !reflect.DeepEqual(got, []string{"192.168.0.0/32", "192.168.0.2/31"}) {
		t.Fatal(got)
	}
	if got := subtractPrefix(netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("0.0.0.0/0")); len(got) != 0 {
		t.Fatal(got)
	}
	if got := subtractPrefix(netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fc00::/7")); len(got) != 1 {
		t.Fatal(got)
	}
}

const lanDirectTestConfig = `
state_dir: ./state
interface: en0
tailscale:
  exit_node: 100.64.0.10
  domains: [gateway.example.internal]
dns:
  direct: system
  direct_ipv6: false
  magic_domains: [tail12345.ts.net]
rules:
  mode: %MODE%
  global_lan_direct: %LAN%
  direct_ips: [192.168.0.0/16]
tun:
  enabled: true
`

func compileLANDirectTest(t *testing.T, mode, lan string) (Config, Compiled, object) {
	t.Helper()
	text := strings.NewReplacer("%MODE%", mode, "%LAN%", lan).Replace(lanDirectTestConfig)
	config, err := loadTestConfig(t, text)
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := Compile(config)
	if err != nil {
		t.Fatal(err)
	}
	var native object
	if err := json.Unmarshal(compiled.JSON, &native); err != nil {
		t.Fatal(err)
	}
	return config, compiled, native
}

func TestGlobalLANDirectKeepsLocalNetworkOffTheExit(t *testing.T) {
	config, compiled, native := compileLANDirectTest(t, "global", "true")
	if !config.Rules.GlobalLANDirect {
		t.Fatal("rules.global_lan_direct was not loaded")
	}
	route := native["route"].(map[string]any)
	if route["final"] != "tailnet" || route["default_domain_resolver"] != "dns-proxy" {
		t.Fatal("Internet traffic can leave Global's exit:", route)
	}
	outbounds := native["outbounds"].([]any)
	if len(outbounds) != 1 {
		t.Fatal("local-network exception has no direct outbound:", outbounds)
	}
	direct := outbounds[0].(map[string]any)
	if direct["tag"] != "direct" || direct["type"] != "direct" || direct["domain_resolver"] != "dns-direct" || direct["bind_interface"] != "en0" {
		t.Fatal("direct outbound does not use the physical network:", direct)
	}

	want := prefixStrings(lanDirectPrefixes())
	var tun map[string]any
	for _, item := range native["inbounds"].([]any) {
		if inbound := item.(map[string]any); inbound["type"] == "tun" {
			tun = inbound
		}
	}
	excluded, _ := json.Marshal(tun["route_exclude_address"])
	if wanted, _ := json.Marshal(lanBypassPrefixes); string(excluded) != string(wanted) {
		t.Fatalf("TUN excludes %s, want %s", excluded, wanted)
	}
	// Private unicast must stay in the TUN so a tailscale.domains answer in a
	// private range is still routed by its Tailnet domain rule.
	for _, text := range lanBypassPrefixes {
		prefix := netip.MustParsePrefix(text)
		for _, kept := range []string{"10.0.0.5", "172.16.0.1", "192.168.1.1", "fd12::1", "100.64.0.1",
			"fd7a:115c:a1e0::5", "172.31.255.2", "fd74:6169:6c73::2"} {
			if prefix.Contains(netip.MustParseAddr(kept)) {
				t.Fatalf("%s bypasses the TUN through %s", kept, prefix)
			}
		}
	}

	rules := route["rules"].([]any)
	position := func(match func(map[string]any) bool) int {
		return slices.IndexFunc(rules, func(item any) bool { return match(item.(map[string]any)) })
	}
	tailnetSuffix := position(func(rule map[string]any) bool {
		return rule["outbound"] == "tailnet" && reflect.DeepEqual(rule["domain_suffix"], []any{"gateway.example.internal"})
	})
	tailnetCIDR := position(func(rule map[string]any) bool {
		return rule["outbound"] == "tailnet" && rule["ip_cidr"] != nil
	})
	localNames := position(func(rule map[string]any) bool {
		return rule["outbound"] == "direct" && rule["domain_suffix"] != nil
	})
	localCIDR := position(func(rule map[string]any) bool {
		return rule["outbound"] == "direct" && rule["ip_cidr"] != nil
	})
	if tailnetSuffix < 0 || tailnetCIDR < 0 || localNames < 0 || localCIDR < 0 ||
		tailnetSuffix > localNames || tailnetCIDR > localNames {
		t.Fatalf("Tailnet rules must precede local-network rules: %v", rules)
	}
	if got := rules[localCIDR].(map[string]any)["ip_cidr"]; len(got.([]any)) != len(want) {
		t.Fatalf("route and TUN exclusions differ: %v", got)
	}
	for _, item := range rules {
		rule := item.(map[string]any)
		if rule["outbound"] == "direct" && !reflect.DeepEqual(rule["ip_cidr"], rules[localCIDR].(map[string]any)["ip_cidr"]) &&
			!reflect.DeepEqual(rule["domain_suffix"], []any{"lan", "home.arpa", "local", "localdomain", "internal"}) {
			t.Fatal("a Split exception survives Global:", rule)
		}
	}

	dns := native["dns"].(map[string]any)
	if dns["final"] != "dns-proxy" {
		t.Fatal("Global DNS can fall back to direct")
	}
	dnsRules := dns["rules"].([]any)
	dnsPosition := func(match func(map[string]any) bool) int {
		return slices.IndexFunc(dnsRules, func(item any) bool { return match(item.(map[string]any)) })
	}
	magic := dnsPosition(func(rule map[string]any) bool {
		return reflect.DeepEqual(rule["domain_suffix"], []any{"tail12345.ts.net"})
	})
	noAAAA := dnsPosition(func(rule map[string]any) bool {
		return rule["rcode"] == "NOERROR" && reflect.DeepEqual(rule["domain_suffix"], []any{"lan", "home.arpa", "local", "localdomain", "internal"})
	})
	names := dnsPosition(func(rule map[string]any) bool {
		return rule["server"] == "dns-direct" && reflect.DeepEqual(rule["domain_suffix"], []any{"lan", "home.arpa", "local", "localdomain", "internal"})
	})
	ptr := dnsPosition(func(rule map[string]any) bool {
		return rule["server"] == "dns-direct" && reflect.DeepEqual(rule["query_type"], []any{"PTR"})
	})
	fake := dnsPosition(func(rule map[string]any) bool { return rule["server"] == "dns-fake" })
	if magic < 0 || names < 0 || ptr < 0 || fake < 0 || noAAAA < 0 || magic > names || noAAAA > names || names > fake || ptr > fake {
		t.Fatalf("local names must resolve directly after Tailnet names and before fake IPs: %v", dnsRules)
	}
	if TailscaleEnabled {
		if err := Check(compiled); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGlobalLANDirectOffAndSplitAreUnchanged(t *testing.T) {
	// Each test configuration lives in its own directory; compare policy only.
	// Paths appear JSON-escaped, which matters for Windows backslashes.
	normalized := func(config Config, compiled Compiled) string {
		encoded, _ := json.Marshal(config.StateDir)
		return strings.ReplaceAll(string(compiled.JSON), strings.Trim(string(encoded), `"`), "STATE")
	}
	offConfig, off, _ := compileLANDirectTest(t, "global", "false")
	data := strings.Replace(lanDirectTestConfig, "  global_lan_direct: %LAN%\n", "", 1)
	config, err := loadTestConfig(t, strings.ReplaceAll(data, "%MODE%", "global"))
	if err != nil {
		t.Fatal(err)
	}
	absent, err := Compile(config)
	if err != nil {
		t.Fatal(err)
	}
	if normalized(offConfig, off) != normalized(config, absent) {
		t.Fatal("an explicit false changed Global compilation")
	}
	if strings.Contains(string(off.JSON), "route_exclude_address") {
		t.Fatal("Global excludes local networks without the option")
	}
	onConfig, splitOn, _ := compileLANDirectTest(t, "split", "true")
	offConfig, splitOff, _ := compileLANDirectTest(t, "split", "false")
	if normalized(onConfig, splitOn) != normalized(offConfig, splitOff) {
		t.Fatal("the Global-only option changed Split compilation")
	}
}

func TestSplitBypassLANDefaultExcludesPrivateAndCarvesConflicts(t *testing.T) {
	config, err := loadTestConfig(t, `
state_dir: ./state
interface: en0
tailscale:
  exit_node: 100.64.0.10
exits:
  - id: office
    exit_node: 100.101.0.11
dns:
  direct: system
  direct_ipv6: false
rules:
  mode: split
  proxy_ips: [192.168.50.0/24, 1.1.1.1/32]
  direct_ips: [172.20.0.0/16, 162.159.207.0/32]
  routes:
    - exit: office
      ips: [10.20.0.0/16]
tun:
  enabled: true
`)
	if err != nil {
		t.Fatal(err)
	}
	if config.TUN.BypassLAN != nil || !config.TUN.BypassLANEnabled() {
		t.Fatalf("omitted tun.bypass_lan must default to true: %+v", config.TUN)
	}
	compiled, err := Compile(config)
	if err != nil {
		t.Fatal(err)
	}
	var native object
	if err := json.Unmarshal(compiled.JSON, &native); err != nil {
		t.Fatal(err)
	}
	var tun map[string]any
	for _, item := range native["inbounds"].([]any) {
		if inbound := item.(map[string]any); inbound["type"] == "tun" {
			tun = inbound
		}
	}
	rawExcluded, ok := tun["route_exclude_address"].([]any)
	if !ok || len(rawExcluded) == 0 {
		t.Fatalf("Split mode with default tun.bypass_lan did not set route_exclude_address: %v", tun)
	}
	excluded := make([]netip.Prefix, len(rawExcluded))
	for index, item := range rawExcluded {
		prefix := netip.MustParsePrefix(item.(string))
		if prefix != prefix.Masked() {
			t.Errorf("non-canonical excluded prefix %s", prefix)
		}
		excluded[index] = prefix
	}
	isExcluded := func(text string) bool {
		addr := netip.MustParseAddr(text)
		return slices.ContainsFunc(excluded, func(prefix netip.Prefix) bool { return prefix.Contains(addr) })
	}
	for _, local := range []string{
		"10.1.2.3", "10.19.255.255", "172.16.0.1", "172.20.1.1", "172.31.254.1",
		"192.168.1.1", "192.168.4.63", "192.168.49.255", "169.254.10.20",
		"224.0.0.251", "239.255.255.250", "255.255.255.255",
		"fd12::1", "fe80::1", "ff02::fb",
	} {
		if !isExcluded(local) {
			t.Errorf("local destination %s is not excluded from TUN", local)
		}
	}
	for _, kept := range []string{
		"100.64.0.1", "100.100.100.100", "100.101.0.11", "fd7a:115c:a1e0::5",
		"172.31.255.0", "172.31.255.1", "172.31.255.2", "172.31.255.3",
		"fd74:6169:6c73::1", "fd74:6169:6c73::2",
		"198.18.0.1", "2001:2::1",
		"192.168.50.10", "10.20.1.1",
		"8.8.8.8", "1.1.1.1", "2606:4700::1111", "162.159.207.0",
	} {
		if isExcluded(kept) {
			t.Errorf("%s must stay routed into TUN", kept)
		}
	}
	// Verify rules.direct_ips remains in userspace route rules (for proxy-in and public CIDRs).
	route := native["route"].(map[string]any)
	hasDirectIPs := slices.ContainsFunc(route["rules"].([]any), func(item any) bool {
		rule := item.(map[string]any)
		return rule["outbound"] == "direct" && reflect.DeepEqual(rule["ip_cidr"], []any{"172.20.0.0/16", "162.159.207.0/32"})
	})
	if !hasDirectIPs {
		t.Fatalf("rules.direct_ips rule disappeared from compiled config: %v", route["rules"])
	}
	// Exercise sing-tun's real route expansion with route_exclude_address.
	options, err := parseNative(engineContext(context.Background()), compiled.JSON)
	if err != nil {
		t.Fatal(err)
	}
	tunConfig := options.Inbounds[1].Options.(*option.TunInboundOptions)
	nativeRoutes := singtun.Options{AutoRoute: tunConfig.AutoRoute, StrictRoute: tunConfig.StrictRoute}
	for _, prefix := range tunConfig.Address {
		if prefix.Addr().Is4() {
			nativeRoutes.Inet4Address = append(nativeRoutes.Inet4Address, prefix)
		} else {
			nativeRoutes.Inet6Address = append(nativeRoutes.Inet6Address, prefix)
		}
	}
	for _, prefix := range tunConfig.RouteExcludeAddress {
		if prefix.Addr().Is4() {
			nativeRoutes.Inet4RouteExcludeAddress = append(nativeRoutes.Inet4RouteExcludeAddress, prefix)
		} else {
			nativeRoutes.Inet6RouteExcludeAddress = append(nativeRoutes.Inet6RouteExcludeAddress, prefix)
		}
	}
	ranges, err := nativeRoutes.BuildAutoRouteRanges(false)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("excluded=%d prefixes, BuildAutoRouteRanges=%d routes", len(excluded), len(ranges))
	captures := func(text string) bool {
		addr := netip.MustParseAddr(text)
		return slices.ContainsFunc(ranges, func(prefix netip.Prefix) bool { return prefix.Contains(addr) })
	}
	if runtime.GOOS == "darwin" {
		for _, prefix := range ranges {
			if prefix.Bits() == 0 {
				t.Fatalf("TUN would replace the physical default route: %v", ranges)
			}
		}
	}
	for _, bypassed := range []string{"192.168.4.63", "10.1.2.3", "172.20.1.1", "169.254.10.20", "224.0.0.251", "255.255.255.255", "fd12::1", "fe80::1", "ff02::fb"} {
		if captures(bypassed) {
			t.Errorf("TUN still captures bypassed address %s", bypassed)
		}
	}
	for _, kept := range []string{"172.31.255.2", "fd74:6169:6c73::2", "100.64.0.1", "fd7a:115c:a1e0::5", "198.18.0.1", "2001:2::1", "192.168.50.10", "10.20.1.1", "8.8.8.8", "2606:4700::1111"} {
		if !captures(kept) {
			t.Errorf("TUN dropped address %s", kept)
		}
	}
	if TailscaleEnabled {
		if err := Check(compiled); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSplitBypassLANFalseAndProxyOnlyOmitExclusions(t *testing.T) {
	for _, tc := range []struct {
		name string
		yaml string
	}{
		{
			name: "explicit false",
			yaml: "state_dir: ./state\ntailscale:\n  exit_node: 100.64.0.10\nrules:\n  mode: split\ntun:\n  enabled: true\n  bypass_lan: false\n",
		},
		{
			name: "proxy-only default",
			yaml: "state_dir: ./state\ntailscale:\n  exit_node: 100.64.0.10\nrules:\n  mode: split\ntun:\n  enabled: false\n",
		},
		{
			name: "proxy-only explicit true",
			yaml: "state_dir: ./state\ntailscale:\n  exit_node: 100.64.0.10\nrules:\n  mode: split\ntun:\n  enabled: false\n  bypass_lan: true\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, err := loadTestConfig(t, tc.yaml)
			if err != nil {
				t.Fatal(err)
			}
			compiled, err := Compile(config)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(compiled.JSON), "route_exclude_address") {
				t.Fatalf("%s unexpectedly emitted route_exclude_address: %s", tc.name, compiled.JSON)
			}
		})
	}
}

func TestGlobalIgnoresTUNBypassLAN(t *testing.T) {
	for _, globalLAN := range []string{"false", "true"} {
		t.Run("global_lan_direct="+globalLAN, func(t *testing.T) {
			config, err := loadTestConfig(t, strings.ReplaceAll(`
state_dir: ./state
interface: en0
tailscale:
  exit_node: 100.64.0.10
  domains: [gateway.example.internal]
rules:
  mode: global
  global_lan_direct: %LAN%
tun:
  enabled: true
  bypass_lan: true
`, "%LAN%", globalLAN))
			if err != nil {
				t.Fatal(err)
			}
			compiled, err := Compile(config)
			if err != nil {
				t.Fatal(err)
			}
			var native object
			if err := json.Unmarshal(compiled.JSON, &native); err != nil {
				t.Fatal(err)
			}
			var tun map[string]any
			for _, item := range native["inbounds"].([]any) {
				if inbound := item.(map[string]any); inbound["type"] == "tun" {
					tun = inbound
				}
			}
			if globalLAN == "false" {
				if _, exists := tun["route_exclude_address"]; exists {
					t.Fatalf("Global Kill Switch must not honor tun.bypass_lan: %v", tun["route_exclude_address"])
				}
				return
			}
			got, _ := json.Marshal(tun["route_exclude_address"])
			want, _ := json.Marshal(lanBypassPrefixes)
			if string(got) != string(want) {
				t.Fatalf("Global with global_lan_direct=true got %s, want %s", got, want)
			}
		})
	}
}
