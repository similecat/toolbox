package mesh

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// Endpoint represents a reachable worker endpoint advertised to Toolbox Service Discovery.
type Endpoint struct {
	Protocol string `json:"protocol"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Scope    string `json:"scope"`
}

// BaseURL returns the properly formatted http(s)://host:port URL (bracketing IPv6 literals).
func (e Endpoint) BaseURL() string {
	proto := e.Protocol
	if proto == "" {
		proto = "http"
	}
	return fmt.Sprintf("%s://%s", proto, net.JoinHostPort(e.Host, fmt.Sprintf("%d", e.Port)))
}

// IsUsableIPv4 returns true if ip is a non-loopback, non-link-local, unicast IPv4 address.
func IsUsableIPv4(ip net.IP) bool {
	if ip == nil {
		return false
	}
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	if v4.IsLoopback() || v4.IsLinkLocalUnicast() || v4.IsLinkLocalMulticast() || v4.IsUnspecified() || v4.IsMulticast() {
		return false
	}
	return true
}

// ClassifyIPv6 returns a priority score: 3=global unicast, 2=ULA/private, 0=unusable.
func ClassifyIPv6(ip net.IP) int {
	if ip == nil || ip.To4() != nil {
		return 0
	}
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return 0
	}
	// ULA fc00::/7
	if len(ip) == net.IPv6len && (ip[0]&0xfe) == 0xfc {
		return 2
	}
	if ip.IsGlobalUnicast() {
		return 3
	}
	return 0
}

// DiscoverPrimaryIPv4 returns the host's primary outbound LAN/routable IPv4 address.
func DiscoverPrimaryIPv4() string {
	for _, target := range []string{"8.8.8.8:80", "1.1.1.1:80", "10.255.255.255:80"} {
		conn, err := net.DialTimeout("udp4", target, 500*time.Millisecond)
		if err == nil {
			if ua, ok := conn.LocalAddr().(*net.UDPAddr); ok && IsUsableIPv4(ua.IP) {
				_ = conn.Close()
				return ua.IP.String()
			}
			_ = conn.Close()
		}
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if (iface.Flags&net.FlagUp) == 0 || (iface.Flags&net.FlagLoopback) != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok && IsUsableIPv4(ipNet.IP) {
				return ipNet.IP.To4().String()
			}
		}
	}
	return ""
}

// DiscoverPrimaryIPv6 returns the host's highest-priority global/ULA IPv6 address.
func DiscoverPrimaryIPv6() string {
	for _, target := range []string{"[2001:4860:4860::8888]:80", "[2606:4700:4700::1111]:80"} {
		conn, err := net.DialTimeout("udp6", target, 500*time.Millisecond)
		if err == nil {
			if ua, ok := conn.LocalAddr().(*net.UDPAddr); ok && ClassifyIPv6(ua.IP) >= 2 {
				_ = conn.Close()
				return ua.IP.String()
			}
			_ = conn.Close()
		}
	}
	type cand struct {
		score int
		ip    string
	}
	var cands []cand
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if (iface.Flags&net.FlagUp) == 0 || (iface.Flags&net.FlagLoopback) != 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				if ipNet, ok := a.(*net.IPNet); ok {
					if sc := ClassifyIPv6(ipNet.IP); sc > 0 {
						cands = append(cands, cand{score: sc, ip: ipNet.IP.String()})
					}
				}
			}
		}
	}
	if len(cands) == 0 {
		return ""
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].score > cands[j].score })
	return cands[0].ip
}

// DiscoverPublicIP best-effort probes external IPv4 echo services.
func DiscoverPublicIP(timeout time.Duration) string {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	for _, u := range []string{"https://ipv4.icanhazip.com", "https://api.ipify.org"} {
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", "MineclawWorker/1.0")
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
		_ = resp.Body.Close()
		line := strings.TrimSpace(strings.Split(strings.TrimSpace(string(body)), "\n")[0])
		if ip := net.ParseIP(line); IsUsableIPv4(ip) {
			return ip.To4().String()
		}
	}
	return ""
}

// BuildLocalEndpoints builds advertised endpoints for a P2P listener on port.
func BuildLocalEndpoints(protocol string, port int, includePublic bool) []Endpoint {
	if port <= 0 {
		return nil
	}
	if protocol == "" {
		protocol = "http"
	}
	var eps []Endpoint
	eps = append(eps, Endpoint{Protocol: protocol, Host: "127.0.0.1", Port: port, Scope: "loopback"})
	if v4 := DiscoverPrimaryIPv4(); v4 != "" {
		eps = append(eps, Endpoint{Protocol: protocol, Host: v4, Port: port, Scope: "lan_ipv4"})
	}
	if v6 := DiscoverPrimaryIPv6(); v6 != "" {
		eps = append(eps, Endpoint{Protocol: protocol, Host: v6, Port: port, Scope: "ipv6"})
	}
	if hn, err := os.Hostname(); err == nil && hn != "" {
		eps = append(eps, Endpoint{Protocol: protocol, Host: hn, Port: port, Scope: "hostname"})
	}
	if includePublic {
		if pub := DiscoverPublicIP(2 * time.Second); pub != "" {
			eps = append(eps, Endpoint{Protocol: protocol, Host: pub, Port: port, Scope: "public"})
		}
	}
	return eps
}

// LoadOrCreateMachineID loads a persistent machine ID from dataDir or env.
func LoadOrCreateMachineID(explicitID, dataDir string) string {
	if s := strings.TrimSpace(explicitID); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("TOOLBOX_MACHINE_ID")); s != "" {
		return s
	}
	idFile := filepath.Join(dataDir, "machine_id")
	if b, err := os.ReadFile(idFile); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			return s
		}
	}
	hn, _ := os.Hostname()
	if hn == "" {
		hn = "host"
	}
	id := fmt.Sprintf("mc-%s-%d", sanitizeIDPart(hn), time.Now().UnixNano()%1000000)
	_ = os.MkdirAll(dataDir, 0o755)
	_ = os.WriteFile(idFile, []byte(id+"\n"), 0o600)
	return id
}

// OSSummary returns a compact OS/Arch descriptor matching worker_sdk.py.
func OSSummary() string {
	return fmt.Sprintf("%s %s", runtime.GOOS, runtime.GOARCH)
}

func sanitizeIDPart(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return "node"
	}
	if len(out) > 48 {
		return out[:48]
	}
	return out
}
