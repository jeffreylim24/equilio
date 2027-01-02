package main

import (
	"crypto/x509"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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

// startHTTPSMerchant is startMerchant for a server that speaks HTTPS and offers HTTP/2, as most real
// ones do. It also returns a webhook client that trusts the server's certificate.
func startHTTPSMerchant(t *testing.T, handler http.HandlerFunc) (url string, client *http.Client) {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	client = testClient()
	trusted := srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	trustOnly(client, trusted)
	return srv.URL, client
}

// trustOnly makes a webhook client trust only these authorities. It leaves the rest of the TLS settings as
// they are in production: replacing them once hid that no webhook could reach a server with HTTP/2.
func trustOnly(client *http.Client, authorities *x509.CertPool) {
	client.Transport.(*http.Transport).TLSClientConfig.RootCAs = authorities
}

// TestWebhookClient_NoHTTP2 calls a server that prefers HTTP/2. Over that, a server could make Go's client
// write to our log without end, so the call must go over HTTP/1.1, and it must still get through.
func TestWebhookClient_NoHTTP2(t *testing.T) {
	var protocol string
	url, client := startHTTPSMerchant(t, func(_ http.ResponseWriter, r *http.Request) { protocol = r.Proto })

	res, err := client.Post(url, "application/json", nil)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	res.Body.Close()

	if res.StatusCode != http.StatusOK || protocol != "HTTP/1.1" {
		t.Errorf("status %d over %s, want 200 over HTTP/1.1", res.StatusCode, protocol)
	}
}

// answerRaw is a merchant whose server answers with exactly these bytes and closes the connection.
func answerRaw(t *testing.T, answer string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		conn.Write([]byte(answer)) // fails if the client stops reading halfway, which is fine
	}
}

// TestWebhookClient_UnaskedAnswer: what a server sends after its answer is logged by Go itself, so there
// must not be much of it.
func TestWebhookClient_UnaskedAnswer(t *testing.T) {
	merchant := startMerchant(t, answerRaw(t, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"+strings.Repeat("\x00", 10_000)))
	var logged safeBuffer // the client's own goroutine writes to it
	previous := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(previous)

	res, err := testClient().Post(merchant, "application/json", nil)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	res.Body.Close()

	for deadline := time.Now().Add(5 * time.Second); logged.String() == ""; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("nothing was logged, so this didn't test how much")
		}
	}
	if got := len(logged.String()); got > 3000 {
		t.Errorf("%d bytes were logged, want at most 3,000", got)
	}
}

// TestWebhookClient_KeepsFewConnections: an idle connection holds the server's certificates, which can take
// megabytes. So a connection is used again, but not once ten other servers have been called since.
func TestWebhookClient_KeepsFewConnections(t *testing.T) {
	client := testClient()
	if timeout := client.Transport.(*http.Transport).IdleConnTimeout; timeout != 30*time.Second {
		t.Errorf("idle connections are kept for %v, want 30 s", timeout)
	}
	post := func(url string) {
		t.Helper()
		res, err := client.Post(url, "application/json", nil)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		res.Body.Close()
	}
	var clientAddr string // a new connection has a new one
	first := startMerchant(t, func(_ http.ResponseWriter, r *http.Request) { clientAddr = r.RemoteAddr })
	callOthers := func(n int) {
		for range n {
			post(startMerchant(t, func(http.ResponseWriter, *http.Request) {}))
		}
	}

	post(first)
	original := clientAddr
	callOthers(9)
	post(first)
	if clientAddr != original {
		t.Error("new connection after calling 9 other servers, want the old one used again")
	}
	callOthers(10)
	post(first)
	if clientAddr == original {
		t.Error("old connection still open after calling 10 other servers, want it closed")
	}
}
