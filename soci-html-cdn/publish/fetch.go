package publish

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"soci-html-cdn/encode"
	"syscall"
	"time"
)

// FetchTimeout bounds a remote archive download end to end.
const FetchTimeout = 30 * time.Second

// FillFromArchive returns a Fill that extracts a zip, tar or tar.gz bundle.
func FillFromArchive(data []byte) Fill {
	return func(dir string) error {
		return encode.ExtractArchive(data, dir)
	}
}

// FetchArchive downloads an archive over http(s).
//
// The dialer refuses to connect to a loopback, private, link-local or
// otherwise non-public address. Checking at dial time rather than resolve
// time is what makes this safe against DNS rebinding and against a redirect
// chain that ends somewhere internal: every connection attempt, including
// each redirect hop, goes through the same check. Without it the CDN would be
// a general purpose SSRF proxy for anyone holding an API key.
func FetchArchive(ctx context.Context, rawURL string) ([]byte, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, newError(http.StatusBadRequest, "could not parse the url")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, newError(http.StatusBadRequest, "the url must be http or https")
	}

	ctx, cancel := context.WithTimeout(ctx, FetchTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, newError(http.StatusBadRequest, "could not build a request for the url")
	}
	request.Header.Set("User-Agent", "nonio-html-cdn")

	response, err := publicOnlyClient.Do(request)
	if err != nil {
		return nil, newError(http.StatusBadGateway, "could not fetch the url: %v", redactedFetchError(err))
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return nil, newError(http.StatusBadGateway, "the url returned HTTP %v", response.StatusCode)
	}

	limit := encode.MaxZipCompressedBytes()
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, newError(http.StatusBadGateway, "could not read the url's response")
	}
	if int64(len(data)) > limit {
		return nil, newError(http.StatusRequestEntityTooLarge, "the archive at that url exceeds the %v MB limit", limit>>20)
	}
	return data, nil
}

var publicOnlyClient = &http.Client{
	Timeout: FetchTimeout,
	CheckRedirect: func(_ *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("too many redirects")
		}
		return nil
	},
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout: 10 * time.Second,
			Control: func(_, address string, _ syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return fmt.Errorf("unexpected address %q", address)
				}
				ip := net.ParseIP(host)
				if ip == nil || !isPublicIP(ip) {
					return fmt.Errorf("refusing to connect to non-public address %v", host)
				}
				return nil
			},
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
	},
}

func isPublicIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return false
	}
	// 100.64.0.0/10 (carrier grade NAT, and Tailscale) and the IPv6 unique
	// local range are routable-looking but internal.
	if v4 := ip.To4(); v4 != nil {
		return !(v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127)
	}
	return ip[0]&0xfe != 0xfc
}

// redactedFetchError keeps resolved addresses out of the message so a caller
// cannot use error text to map our internal network.
func redactedFetchError(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Timeout() {
		return "timed out"
	}
	return "connection failed"
}
