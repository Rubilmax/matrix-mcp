package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

var nonPublicNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("168.63.129.16/32"), // Azure platform endpoint
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

var globalIPv6 = netip.MustParsePrefix("2000::/3")

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" || ip.Is6() && !globalIPv6.Contains(ip) {
		return false
	}
	for _, block := range nonPublicNetworks {
		if block.Contains(ip) {
			return false
		}
	}
	return true
}

var publicDialer = net.Dialer{
	Timeout:   30 * time.Second,
	KeepAlive: 30 * time.Second,
	ControlContext: func(_ context.Context, _, addr string, _ syscall.RawConn) error {
		// Check the resolved address at connect time, including fallback attempts.
		target, err := netip.ParseAddrPort(addr)
		if err != nil || !publicIP(target.Addr()) {
			return errors.New("file URL must resolve to a public address")
		}
		return nil
	},
}

func publicHTTPURL(u *url.URL) bool {
	return (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil
}

var publicTransport = func() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = publicDialer.DialContext
	transport.MaxResponseHeaderBytes = 64 << 10
	return transport
}()

var publicFileClient = &http.Client{
	Transport: publicTransport,
	Timeout:   60 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || !publicHTTPURL(req.URL) {
			return errors.New("invalid file redirect")
		}
		return nil
	},
}

func sameOrigin(a, b *url.URL) bool {
	if a.Scheme != b.Scheme || !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	port := "80"
	if a.Scheme == "https" {
		port = "443"
	}
	return defaultPort(a, port) == defaultPort(b, port)
}

func defaultPort(u *url.URL, port string) string {
	if explicit := u.Port(); explicit != "" {
		return explicit
	}
	return port
}

func matrixRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 || req.URL.User != nil || !sameOrigin(req.URL, via[0].URL) {
		return errors.New("Matrix request redirected outside the configured homeserver")
	}
	return nil
}

type mediaTransport struct {
	homeserver *url.URL
	matrix     http.RoundTripper
}

func (t mediaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if sameOrigin(req.URL, t.homeserver) {
		return t.matrix.RoundTrip(req)
	}
	return publicTransport.RoundTrip(req)
}

func downloadAttachment(ctx context.Context, cli *mautrix.Client, uri id.ContentURI, limit int) ([]byte, error) {
	if !id.ValidateServerName(uri.Homeserver) || uri.Homeserver == "." || uri.Homeserver == ".." || !id.IsValidMediaID(uri.FileID) {
		return nil, errors.New("invalid Matrix media URI")
	}
	client := *cli.Client
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client.Transport = mediaTransport{homeserver: cli.HomeserverURL, matrix: transport}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || !publicHTTPURL(req.URL) || req.URL.Scheme != "https" && via[len(via)-1].URL.Scheme == "https" {
			return errors.New("invalid Matrix media redirect")
		}
		if !sameOrigin(req.URL, cli.HomeserverURL) {
			req.Header.Del("Authorization")
			req.Header.Del("Referer")
		} else if !sameOrigin(via[len(via)-1].URL, cli.HomeserverURL) {
			return errors.New("external Matrix media redirect back to the homeserver")
		}
		return nil
	}
	_, resp, err := cli.MakeFullRequestWithResp(ctx, mautrix.FullRequest{
		Method: http.MethodGet, URL: cli.BuildClientURL("v1", "media", "download", uri.Homeserver, uri.FileID),
		Client: &client, DontReadResponse: true,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.ContentLength > int64(limit) {
		return nil, errors.New("attachment exceeds download size limit")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err == nil && len(data) > limit {
		return nil, errors.New("attachment exceeds download size limit")
	}
	return data, err
}
