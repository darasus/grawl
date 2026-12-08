package crawler

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"
)

// errPrivateAddress is returned when a link leads to an address on a
// private network.
var errPrivateAddress = errors.New("private network address")

// 100.64.0.0/10 is shared address space for carrier-grade NAT: not
// reachable from the public internet, though netip does not call it private.
var carrierNAT = netip.MustParsePrefix("100.64.0.0/10")

// newTransport builds the HTTP transport for one crawl.
//
// A crawler fetches URLs it was handed by strangers. Without a guard, a
// page could link to http://localhost:8080/admin or to a cloud metadata
// address, and the crawler would dutifully request it from inside your
// network. So connections to private addresses are refused, with one
// exception: hosts you named yourself as start URLs. Pointing grawl at
// localhost:3000 works; being led there by a link does not.
//
// The check runs on the IP address the connection is about to be made to,
// after DNS, so a public-looking name that resolves to 127.0.0.1 is caught
// too. If a proxy is in use, the address checked is the proxy's.
func newTransport(cfg Config, seedHosts map[string]bool) *http.Transport {
	open := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	guarded := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: refusePrivate}

	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			name, _, _ := net.SplitHostPort(addr)
			if cfg.AllowPrivate || seedHosts[strings.ToLower(name)] {
				return open.DialContext(ctx, network, addr)
			}
			return guarded.DialContext(ctx, network, addr)
		},
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,

		// Idle connections are kept so the next request to a host skips
		// the TCP and TLS handshakes. A crawl of many hosts returns to
		// each one rarely, so they are not kept for long.
		MaxIdleConns:        max(256, 4*cfg.Workers),
		MaxIdleConnsPerHost: cfg.PerHost,
		IdleConnTimeout:     30 * time.Second,
	}
}

// refusePrivate is a net.Dialer Control function. The dialer calls it
// with the resolved address just before connecting; returning an error
// cancels that connection attempt.
func refusePrivate(network, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	if ip := addrPort.Addr(); !isPublic(ip) {
		// %w wraps errPrivateAddress so that errors.Is can find it
		// however many layers net/http adds on top.
		return fmt.Errorf("%s is a %w; grawl connects to those only as a start URL or with AllowPrivate", ip, errPrivateAddress)
	}
	return nil
}

// isPublic reports whether ip is an address on the public internet.
func isPublic(ip netip.Addr) bool {
	ip = ip.Unmap() // ::ffff:127.0.0.1 is 127.0.0.1 in a costume
	switch {
	case !ip.IsValid(),
		ip.IsLoopback(),
		ip.IsPrivate(),          // 10/8, 172.16/12, 192.168/16, fc00::/7
		ip.IsLinkLocalUnicast(), // 169.254/16, where cloud metadata lives; fe80::/10
		ip.IsMulticast(),
		ip.IsUnspecified(),
		carrierNAT.Contains(ip):
		return false
	}
	return true
}
