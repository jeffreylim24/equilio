package main

import (
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"
)

func TestIsPublic(t *testing.T) {
	private := []string{
		"0.0.0.0", "10.0.0.1", "100.64.0.1", "127.0.0.1", "169.254.169.254", "172.16.0.1", "192.0.0.1",
		"192.0.2.1", "192.88.99.1", "192.168.1.1", "198.18.0.1", "198.51.100.1", "203.0.113.1", "224.0.0.1",
		"240.0.0.1", "255.255.255.255",
		"::", "::1", "fe80::1", "fc00::1", "fdaa::3", "ff02::1", "::ffff:10.0.0.1", "64:ff9b::a00:1",
		"2001::1", "2001:db8::1", "2002:a00:1::1", "3fff::1",
		"100.64.0.0", "100.127.255.255", "172.16.0.0", "172.31.255.255", // the edges of two ranges
		"198.19.255.255", "239.255.255.255", "2001:1ff::1", // far inside a range, so it can't be narrowed
		// An address with a zone is only for this machine's networks.
		"fe80::1%en0", "2606:4700:4700::1111%en0", "::ffff:8.8.8.8%en0",
	}
	public := []string{
		"8.8.8.8", "172.32.0.1", "100.128.0.1", "2606:4700:4700::1111", "::ffff:8.8.8.8",
		"100.63.255.255", "100.128.0.0", "172.15.255.255", "172.32.0.0",
	}

	for _, addr := range private {
		if isPublic(netip.MustParseAddr(addr)) {
			t.Errorf("isPublic(%s) = true, want false", addr)
		}
	}
	for _, addr := range public {
		if !isPublic(netip.MustParseAddr(addr)) {
			t.Errorf("isPublic(%s) = false, want true", addr)
		}
	}
}

// TestRefusePrivateAddress checks the strings the dialer hands over, which have a port and can
// have a zone.
func TestRefusePrivateAddress(t *testing.T) {
	for _, address := range []string{"127.0.0.1:80", "[::1]:443", "[2606:4700:4700::1111%en0]:443", "example.com:80", "8.8.8.8", ""} {
		if err := refusePrivateAddress("tcp", address, nil); !errors.Is(err, errPrivateAddress) {
			t.Errorf("address %q: error = %v, want errPrivateAddress", address, err)
		}
	}
	for _, address := range []string{"8.8.8.8:80", "[2606:4700:4700::1111]:443"} {
		if err := refusePrivateAddress("tcp", address, nil); err != nil {
			t.Errorf("address %q: error = %v, want none", address, err)
		}
	}
}

// TestWebhookClient_RefusesPrivateHostname calls a server by a name that resolves to this machine,
// so checking the URL's text would not be enough.
func TestWebhookClient_RefusesPrivateHostname(t *testing.T) {
	var received atomic.Int32
	loopback := startMerchant(t, func(http.ResponseWriter, *http.Request) { received.Add(1) })
	byName, err := url.Parse(loopback)
	if err != nil {
		t.Fatalf("parse %q: %v", loopback, err)
	}
	byName.Host = "localhost:" + byName.Port()

	res, err := newWebhookClient(false).Post(byName.String(), "application/json", nil)
	if err == nil {
		res.Body.Close()
	}
	if !errors.Is(err, errPrivateAddress) {
		t.Errorf("error = %v, want errPrivateAddress", err)
	}
	if n := received.Load(); n != 0 {
		t.Errorf("server received %d requests, want 0", n)
	}

	res, err = newWebhookClient(true).Post(byName.String(), "application/json", nil)
	if err != nil {
		t.Fatalf("in dev mode: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("in dev mode: status = %d, want 200", res.StatusCode)
	}
}

// TestWebhookClient_DoesNotFollowRedirectToPrivate: a public server must not be able to send us on
// to a private one. Both are on this machine here, so the client is in dev mode.
func TestWebhookClient_DoesNotFollowRedirectToPrivate(t *testing.T) {
	var received atomic.Int32
	private := startMerchant(t, func(http.ResponseWriter, *http.Request) { received.Add(1) })
	merchant := startMerchant(t, http.RedirectHandler(private, http.StatusFound).ServeHTTP)

	res, err := newWebhookClient(true).Post(merchant, "application/json", nil)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	res.Body.Close()

	if res.StatusCode != http.StatusFound {
		t.Errorf("status = %d, want the 302 itself", res.StatusCode)
	}
	if n := received.Load(); n != 0 {
		t.Errorf("redirect target received %d requests, want 0", n)
	}
}

func TestWebhookClient_IgnoresProxySettings(t *testing.T) {
	for _, devMode := range []bool{false, true} {
		transport, ok := newWebhookClient(devMode).Transport.(*http.Transport)
		if !ok || transport.Proxy != nil {
			t.Errorf("dev mode %t: the client may use a proxy, want none", devMode)
		}
	}
}

// TestWebhookClient_GivesUpBeforeLeaseEnds: a Timeout of 0 would mean waiting forever.
func TestWebhookClient_GivesUpBeforeLeaseEnds(t *testing.T) {
	if timeout := newWebhookClient(false).Timeout; timeout <= 0 || timeout >= leaseDuration {
		t.Errorf("client timeout = %v, want more than 0 and less than the lease of %v", timeout, leaseDuration)
	}
}
