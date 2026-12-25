package httpapi

import (
	"net/http"
	"net/netip"
	"strings"
)

// ClientIP is clientIP for other packages, such as the admin pages.
func ClientIP(r *http.Request, proxyHops int) netip.Addr {
	return clientIP(r, proxyHops)
}

// clientIP returns the address a request came from.
//
// Each proxy adds the address it was contacted from to the end of
// X-Forwarded-For, and anything before that was sent by the client and can be
// faked. So with n trusted proxies, the n-th entry from the end is the client.
// With none, the header is ignored.
func clientIP(r *http.Request, proxyHops int) netip.Addr {
	if proxyHops > 0 {
		hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		if i := len(hops) - proxyHops; i >= 0 {
			if ip, err := netip.ParseAddr(strings.TrimSpace(hops[i])); err == nil {
				return ip
			}
		}
	}
	addr, _ := netip.ParseAddrPort(r.RemoteAddr) // always valid from net/http
	return addr.Addr()
}
