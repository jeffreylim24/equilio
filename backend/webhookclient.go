package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"syscall"
	"time"
)

const (
	// maxResponseHeaderBytes is for all headers of an answer together. We only need its status, and Go's
	// own limit of 10 MB can take over 150 MB of memory: one answer could crash a small server.
	maxResponseHeaderBytes = 16 << 10
	// clientReadBuffer also limits how much Go logs of what a server sends without being asked.
	clientReadBuffer = 512

	// An idle connection holds the server's certificates, and 100 of them (Go's default) took over 350 MB.
	maxIdleConns    = 10
	idleConnTimeout = 30 * time.Second
)

// errPrivateAddress is why a webhook to a private address is not sent.
var errPrivateAddress = errors.New("address is not public")

// newWebhookClient returns the HTTP client for calling merchants' servers. It refuses to connect
// to private addresses, so that a merchant's URL can't be used to reach our own network. devMode
// allows them, for a server on this machine.
//
// It also limits what a server can cost us, in memory and in log lines. What Go has no setting for is the
// size of the server's certificates: up to about 4 MB of memory for each open connection, so few are kept
// open. The caller needn't read the answer's body: closing it reads at most 256 KB more, in the background.
func newWebhookClient(devMode bool) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// A proxy would do the connecting for us, and the check would only see the proxy's address.
	transport.Proxy = nil
	transport.MaxResponseHeaderBytes = maxResponseHeaderBytes
	transport.ReadBufferSize = clientReadBuffer
	transport.MaxIdleConns = maxIdleConns
	transport.IdleConnTimeout = idleConnTimeout
	// No HTTP/2: Go logs a line for every 9-byte frame of a type it doesn't know, without a limit, and keeps
	// up to 1 MB for each idle connection. Nearly every server that offers HTTP/2 speaks HTTP/1.1 too.
	transport.Protocols = new(http.Protocols)
	transport.Protocols.SetHTTP1(true)
	// Protocols is only what we speak. This is what we offer, and the clone comes with HTTP/2 in it: a server
	// that picked that would not understand us.
	transport.TLSClientConfig = &tls.Config{NextProtos: []string{"http/1.1"}}
	if !devMode {
		// The timeouts are the default transport's. Control runs on the resolved IP of every
		// connection, so DNS can't give one answer to the check and another to the connection.
		dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: refusePrivateAddress}
		transport.DialContext = dialer.DialContext
	}
	return &http.Client{
		Transport: transport,
		Timeout:   sendTimeout,
		// Don't follow redirects: Go would turn most redirected POSTs into a GET without the
		// body, and a 200 to that would look like a delivery.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// refusePrivateAddress is a net.Dialer's Control function: it stops a connection before it is
// made, unless address, an "ip:port", is public.
func refusePrivateAddress(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil || !isPublic(addrPort.Addr()) {
		return fmt.Errorf("%w: %s", errPrivateAddress, address)
	}
	return nil
}

var (
	// privateIPv4 lists the IPv4 ranges that are not on the public internet.
	privateIPv4 = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),       // this network
		netip.MustParsePrefix("10.0.0.0/8"),      // private
		netip.MustParsePrefix("100.64.0.0/10"),   // shared by a provider's customers
		netip.MustParsePrefix("127.0.0.0/8"),     // loopback
		netip.MustParsePrefix("169.254.0.0/16"),  // link-local, including cloud metadata
		netip.MustParsePrefix("172.16.0.0/12"),   // private
		netip.MustParsePrefix("192.0.0.0/24"),    // protocol assignments
		netip.MustParsePrefix("192.0.2.0/24"),    // documentation
		netip.MustParsePrefix("192.88.99.0/24"),  // old 6to4 relays
		netip.MustParsePrefix("192.168.0.0/16"),  // private
		netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
		netip.MustParsePrefix("198.51.100.0/24"), // documentation
		netip.MustParsePrefix("203.0.113.0/24"),  // documentation
		netip.MustParsePrefix("224.0.0.0/4"),     // multicast
		netip.MustParsePrefix("240.0.0.0/4"),     // reserved, and broadcast
	}

	// IPv6 is the other way round: only globalIPv6 is public, apart from the exceptions in it.
	globalIPv6    = netip.MustParsePrefix("2000::/3")
	privateGlobal = []netip.Prefix{
		netip.MustParsePrefix("2001::/23"),     // protocol assignments, including Teredo
		netip.MustParsePrefix("2001:db8::/32"), // documentation
		netip.MustParsePrefix("2002::/16"),     // 6to4, which wraps an IPv4 address
		netip.MustParsePrefix("3fff::/20"),     // documentation
	}
)

// isPublic reports whether addr is on the public internet.
func isPublic(addr netip.Addr) bool {
	// A zone names one of this machine's network links. Checked first, because Unmap drops it.
	if addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap() // ::ffff:10.0.0.1 connects to 10.0.0.1
	contains := func(prefix netip.Prefix) bool { return prefix.Contains(addr) }
	if addr.Is4() {
		return !slices.ContainsFunc(privateIPv4, contains)
	}
	return contains(globalIPv6) && !slices.ContainsFunc(privateGlobal, contains)
}
