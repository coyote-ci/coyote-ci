package auth

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var errOIDCOutbound = errors.New("OIDC outbound request rejected")

const oidcResponseLimit = 1 << 20

type OIDCOutboundPolicy struct {
	ExtraOrigins []string
}

func oidcHTTPSOrigin(address *url.URL) (string, error) {
	if address.Scheme != "https" || address.Hostname() == "" || address.User != nil || address.Fragment != "" || address.Opaque != "" ||
		strings.ContainsAny(address.Host, "%\\") || strings.HasSuffix(address.Hostname(), ".") {
		return "", errOIDCOutbound
	}
	host := strings.ToLower(address.Host)
	if address.Port() == "443" {
		host = strings.TrimSuffix(host, ":443")
	}
	return "https://" + host, nil
}

func (policy OIDCOutboundPolicy) origins(issuer string) (map[string]bool, error) {
	parsed, err := url.Parse(issuer)
	if err != nil {
		return nil, errOIDCOutbound
	}
	origin, err := oidcHTTPSOrigin(parsed)
	if err != nil {
		return nil, err
	}
	origins := map[string]bool{origin: true}
	if issuer == googleOIDCIssuer {
		origins["https://oauth2.googleapis.com"] = true
		origins["https://www.googleapis.com"] = true
	}
	for _, candidate := range policy.ExtraOrigins {
		address, parseErr := url.Parse(candidate)
		if parseErr != nil || (address.Path != "" && address.Path != "/") || address.RawQuery != "" || address.ForceQuery {
			return nil, errOIDCOutbound
		}
		allowed, originErr := oidcHTTPSOrigin(address)
		if originErr != nil {
			return nil, originErr
		}
		origins[allowed] = true
	}
	return origins, nil
}

func (policy OIDCOutboundPolicy) ValidateIssuer(issuer string) error {
	_, err := policy.origins(issuer)
	return err
}

func (policy OIDCOutboundPolicy) client(issuer string) (*http.Client, func(string) bool, error) {
	origins, err := policy.origins(issuer)
	if err != nil {
		return nil, nil, err
	}
	allowed := func(raw string) bool {
		address, parseErr := url.Parse(raw)
		if parseErr != nil {
			return false
		}
		origin, originErr := oidcHTTPSOrigin(address)
		return originErr == nil && origins[origin]
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DialContext:         newOIDCDialer(net.DefaultResolver.LookupNetIP, dialer.DialContext),
		TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 5 * time.Second,
		MaxResponseHeaderBytes: 64 << 10, DisableKeepAlives: true,
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: oidcBoundedTransport{transport, allowed},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, allowed, nil
}

func newOIDCDialer(lookup func(context.Context, string, string) ([]netip.Addr, error), dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, errOIDCOutbound
		}
		var addresses []netip.Addr
		if literal, parseErr := netip.ParseAddr(host); parseErr == nil {
			addresses = []netip.Addr{literal}
		} else {
			addresses, err = lookup(ctx, "ip", host)
			if err != nil {
				return nil, errOIDCOutbound
			}
		}
		for _, ip := range addresses {
			if !oidcPublicIP(ip) {
				return nil, errOIDCOutbound
			}
		}
		for _, ip := range addresses {
			conn, dialErr := dial(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			if dialErr == nil {
				return conn, nil
			}
		}
		return nil, errOIDCOutbound
	}
}

var oidcSpecialNetworks = func() []netip.Prefix {
	ranges := []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20"}
	prefixes := make([]netip.Prefix, 0, len(ranges))
	for _, network := range ranges {
		prefixes = append(prefixes, netip.MustParsePrefix(network))
	}
	return prefixes
}()

var oidcGlobalIPv6 = netip.MustParsePrefix("2000::/3")

func oidcPublicIP(address netip.Addr) bool {
	if address.Zone() != "" {
		return false
	}
	ip := address.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !oidcGlobalIPv6.Contains(ip)) {
		return false
	}
	for _, network := range oidcSpecialNetworks {
		if network.Contains(ip) {
			return false
		}
	}
	return true
}

type oidcBoundedTransport struct {
	next    http.RoundTripper
	allowed func(string) bool
}

func (transport oidcBoundedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !transport.allowed(req.URL.String()) || req.Host != "" && req.Host != req.URL.Host {
		return nil, errOIDCOutbound
	}
	response, err := transport.next.RoundTrip(req)
	if err != nil {
		return nil, errOIDCOutbound
	}
	if response.StatusCode >= 300 && response.StatusCode < 400 || response.ContentLength > oidcResponseLimit {
		_ = response.Body.Close()
		return nil, errOIDCOutbound
	}
	response.Body = &oidcBoundedBody{source: response.Body, limit: oidcResponseLimit}
	return response, nil
}

type oidcBoundedBody struct {
	source io.ReadCloser
	limit  int
}

func (body *oidcBoundedBody) Read(buf []byte) (int, error) {
	count, err := body.source.Read(buf[:min(len(buf), body.limit+1)])
	if count > body.limit {
		return 0, errOIDCOutbound
	}
	body.limit -= count
	return count, err
}

func (body *oidcBoundedBody) Close() error { return body.source.Close() }
