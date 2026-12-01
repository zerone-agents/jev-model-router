package routing

import (
	"net"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// NormalizeProxyURL validates explicit, unauthenticated generation proxies.
// Errors never include the supplied URL, which may contain rejected credentials.
func NormalizeProxyURL(raw string) (string, error) {
	invalid := func() (string, error) { return "", Fail("invalid_request", "invalid provider proxy URL") }
	if raw == "" || !utf8.ValidString(raw) || utf8.RuneCountInString(raw) > 4096 || strings.ContainsAny(raw, "?#@%$\\{}") {
		return invalid()
	}
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return invalid()
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return invalid()
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "socks5") || u.User != nil || u.Opaque != "" || (u.Path != "" && u.Path != "/") {
		return invalid()
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || host == "" || port == "" {
		return invalid()
	}
	if strings.ContainsAny(host, "[]:") && net.ParseIP(host) == nil {
		return invalid()
	}
	if strings.HasPrefix(u.Host, "[") && net.ParseIP(host) == nil {
		return invalid()
	}
	for _, r := range port {
		if r < '0' || r > '9' {
			return invalid()
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return invalid()
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(host), strconv.Itoa(n)), nil
}

func (p Provider) CanonicalProxyURL() (string, error) {
	if p.ProxyURL == nil {
		return "", nil
	}
	return NormalizeProxyURL(*p.ProxyURL)
}
