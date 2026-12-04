package publish

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFetchArchiveRejectsBadSchemes(t *testing.T) {
	for _, url := range []string{"file:///etc/passwd", "ftp://example.com/a.zip", "gopher://example.com", "://nope"} {
		if _, err := FetchArchive(context.Background(), url); err == nil {
			t.Fatalf("expected %q to be rejected", url)
		}
	}
}

// Every archive_url download has to be refused when it resolves to an address
// inside our own network, or the CDN becomes an SSRF proxy for anyone with an
// API key. The check lives in the dialer, so a hostname that resolves to
// loopback is caught just as a literal 127.0.0.1 is.
func TestFetchArchiveRefusesPrivateAddresses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("PK\x03\x04"))
	}))
	defer server.Close()

	_, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}

	for _, host := range []string{"127.0.0.1", "localhost", "[::1]", "169.254.169.254", "10.0.0.1", "192.168.1.1", "100.64.0.1"} {
		url := "http://" + host + ":" + port + "/site.zip"
		_, err := FetchArchive(context.Background(), url)
		if err == nil {
			t.Fatalf("expected %q to be refused", url)
		}
		if StatusOf(err) != http.StatusBadGateway {
			t.Fatalf("%q: got status %v, want 502", url, StatusOf(err))
		}
		if strings.Contains(err.Error(), host) {
			t.Fatalf("the error for %q leaks the address it tried: %v", url, err)
		}
	}
}

func TestIsPublicIP(t *testing.T) {
	cases := map[string]bool{
		"8.8.8.8":         true,
		"1.1.1.1":         true,
		"2606:4700::1111": true,
		"127.0.0.1":       false,
		"0.0.0.0":         false,
		"10.1.2.3":        false,
		"172.16.0.1":      false,
		"192.168.0.1":     false,
		"169.254.169.254": false,
		"100.64.0.1":      false,
		"100.128.0.1":     true,
		"224.0.0.1":       false,
		"::1":             false,
		"fe80::1":         false,
		"fd00::1":         false,
	}
	for address, want := range cases {
		ip := net.ParseIP(address)
		if ip == nil {
			t.Fatalf("could not parse %v", address)
		}
		if got := isPublicIP(ip); got != want {
			t.Fatalf("isPublicIP(%v) = %v, want %v", address, got, want)
		}
	}
}
