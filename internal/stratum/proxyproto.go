package stratum

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// A DDoS proxy in front of the stratum port (one that forwards TCP) hides the miners' addresses: every
// connection comes from the proxy's few addresses, and the per-address limit, the ban on bad shares and
// the miner map would all hit the proxy instead of the miner. Such a proxy can prefix each connection
// with a PROXY protocol v2 header that carries the miner's real address.
//
// ProxyListener reads that header, but only from the sources it is told to trust: a header from anyone
// else would let a miner claim any address it likes. A trusted source that sends no valid header is
// hung up on, so a misconfigured proxy shows up at once instead of as one address for everyone.
// Connections from untrusted sources pass through untouched, so miners on the local network can still
// connect directly.
//
// Accept never waits for a header: each connection reads its own in a goroutine, under a deadline, so a
// slow or silent connection does not hold up the others.

// proxyV2Sig is the fixed 12-byte start of a PROXY protocol v2 header.
var proxyV2Sig = []byte{0x0D, 0x0A, 0x0D, 0x0A, 0x00, 0x0D, 0x0A, 0x51, 0x55, 0x49, 0x54, 0x0A}

const (
	proxyHeaderTimeout = 5 * time.Second
	proxyMaxPayload    = 1024 // addresses plus TLVs; real proxies send well under this
	proxyAcceptQueue   = 64
)

// ParseTrustedCIDRs reads a comma-separated list of CIDRs or single addresses.
func ParseTrustedCIDRs(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range strings.Split(s, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if strings.Contains(f, "/") {
			p, err := netip.ParsePrefix(f)
			if err != nil {
				return nil, err
			}
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(f)
		if err != nil {
			return nil, err
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	if len(out) == 0 {
		return nil, errors.New("no address in the list")
	}
	return out, nil
}

// ProxyListener wraps a listener and replaces the remote address of connections from trusted sources
// with the one in their PROXY v2 header.
type ProxyListener struct {
	net.Listener
	trusted []netip.Prefix
	conns   chan net.Conn
	errc    chan error    // errors that pass
	ended   chan struct{} // the listener underneath is closed
	done    chan struct{}
	once    sync.Once
	// OnReject, when set, hears about a trusted connection that sent no valid header.
	OnReject func(from string, err error)
}

// NewProxyListener starts accepting on ln.
func NewProxyListener(ln net.Listener, trusted []netip.Prefix) *ProxyListener {
	p := &ProxyListener{Listener: ln, trusted: trusted, conns: make(chan net.Conn, proxyAcceptQueue),
		errc: make(chan error, 1), ended: make(chan struct{}), done: make(chan struct{})}
	go p.loop()
	return p
}

func (p *ProxyListener) isTrusted(addr net.Addr) bool {
	ta, ok := addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	a, ok := netip.AddrFromSlice(ta.IP)
	if !ok {
		return false
	}
	a = a.Unmap()
	for _, pr := range p.trusted {
		if pr.Contains(a) {
			return true
		}
	}
	return false
}

func (p *ProxyListener) loop() {
	var retry backoff
	for {
		c, err := p.Listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				close(p.ended)
				return
			}
			// It passes (Server.Serve): tell whoever accepts, if it has room for one more error.
			select {
			case p.errc <- err:
			default:
			}
			retry.wait(p.done)
			continue
		}
		retry.reset()
		if !p.isTrusted(c.RemoteAddr()) {
			p.deliver(c)
			continue
		}
		go func(c net.Conn) {
			pc, err := readProxyHeader(c)
			if err != nil {
				if p.OnReject != nil {
					p.OnReject(c.RemoteAddr().String(), err)
				}
				c.Close()
				return
			}
			p.deliver(pc)
		}(c)
	}
}

func (p *ProxyListener) deliver(c net.Conn) {
	select {
	case p.conns <- c:
	case <-p.done:
		c.Close()
	}
}

// Accept returns the next connection, with its real remote address.
func (p *ProxyListener) Accept() (net.Conn, error) {
	select {
	case c := <-p.conns:
		return c, nil
	case err := <-p.errc:
		return nil, err
	case <-p.ended:
		return nil, net.ErrClosed
	case <-p.done:
		return nil, net.ErrClosed
	}
}

// Close closes the listener; connections still waiting in the queue are closed.
func (p *ProxyListener) Close() error {
	err := p.Listener.Close()
	p.once.Do(func() { close(p.done) })
	for {
		select {
		case c := <-p.conns:
			c.Close()
		default:
			return err
		}
	}
}

// proxiedConn is a connection whose remote address came from a PROXY header.
type proxiedConn struct {
	net.Conn
	remote net.Addr
}

func (c *proxiedConn) RemoteAddr() net.Addr { return c.remote }

// readProxyHeader reads exactly one PROXY v2 header and nothing past it, so the miner's first bytes stay
// in the connection. A LOCAL header (the proxy's own health check) keeps the connection's own address.
func readProxyHeader(c net.Conn) (net.Conn, error) {
	if err := c.SetReadDeadline(time.Now().Add(proxyHeaderTimeout)); err != nil {
		return nil, err
	}
	var h [16]byte
	if _, err := io.ReadFull(c, h[:]); err != nil {
		return nil, err
	}
	if !bytes.Equal(h[:12], proxyV2Sig) {
		return nil, errors.New("no PROXY v2 header")
	}
	if h[12]>>4 != 2 {
		return nil, errors.New("PROXY header is not version 2")
	}
	n := int(binary.BigEndian.Uint16(h[14:16]))
	if n > proxyMaxPayload {
		return nil, errors.New("PROXY header too long")
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(c, body); err != nil {
		return nil, err
	}
	if err := c.SetReadDeadline(time.Time{}); err != nil {
		return nil, err
	}
	switch h[12] & 0x0F {
	case 0x0: // LOCAL
		return c, nil
	case 0x1: // PROXY
	default:
		return nil, errors.New("unknown PROXY command")
	}
	var ip net.IP
	var port uint16
	switch h[13] {
	case 0x11: // TCP over IPv4
		if n < 12 {
			return nil, errors.New("PROXY header too short for IPv4")
		}
		ip = net.IP(append([]byte(nil), body[0:4]...))
		port = binary.BigEndian.Uint16(body[8:10])
	case 0x21: // TCP over IPv6
		if n < 36 {
			return nil, errors.New("PROXY header too short for IPv6")
		}
		ip = net.IP(append([]byte(nil), body[0:16]...))
		port = binary.BigEndian.Uint16(body[32:34])
	default:
		return nil, errors.New("PROXY header is not TCP")
	}
	return &proxiedConn{Conn: c, remote: &net.TCPAddr{IP: ip, Port: int(port)}}, nil
}
