package stratum

import (
	"bufio"
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
	"time"
)

func proxyV2Header(src net.IP, sport uint16, tlv int) []byte {
	h := append([]byte(nil), proxyV2Sig...)
	var body []byte
	if v4 := src.To4(); v4 != nil {
		h = append(h, 0x21, 0x11)
		body = append(body, v4...)
		body = append(body, 10, 0, 0, 1)
		body = binary.BigEndian.AppendUint16(body, sport)
		body = binary.BigEndian.AppendUint16(body, 7699)
	} else {
		h = append(h, 0x21, 0x21)
		body = append(body, src.To16()...)
		body = append(body, net.ParseIP("::1").To16()...)
		body = binary.BigEndian.AppendUint16(body, sport)
		body = binary.BigEndian.AppendUint16(body, 7699)
	}
	body = append(body, make([]byte, tlv)...)
	h = binary.BigEndian.AppendUint16(h, uint16(len(body)))
	return append(h, body...)
}

func listenProxy(t *testing.T, trusted string) (*ProxyListener, chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tr, err := ParseTrustedCIDRs(trusted)
	if err != nil {
		t.Fatal(err)
	}
	pl := NewProxyListener(ln, tr)
	rej := make(chan error, 4)
	pl.OnReject = func(_ string, err error) { rej <- err }
	t.Cleanup(func() { pl.Close() })
	return pl, rej
}

func acceptOne(t *testing.T, pl *ProxyListener) net.Conn {
	t.Helper()
	type res struct {
		c   net.Conn
		err error
	}
	ch := make(chan res, 1)
	go func() { c, err := pl.Accept(); ch <- res{c, err} }()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatal(r.err)
		}
		return r.c
	case <-time.After(3 * time.Second):
		t.Fatal("no connection accepted")
	}
	return nil
}

// A trusted proxy's header becomes the remote address, and the miner's first line is not eaten.
func TestProxyV2FromTrusted(t *testing.T) {
	for _, src := range []string{"203.0.113.7", "2001:db8::42"} {
		pl, _ := listenProxy(t, "127.0.0.0/8")
		c, err := net.Dial("tcp", pl.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		msg := append(proxyV2Header(net.ParseIP(src), 4321, 7), []byte("{\"id\":1}\n")...)
		if _, err := c.Write(msg); err != nil {
			t.Fatal(err)
		}
		sc := acceptOne(t, pl)
		ip, port, _ := net.SplitHostPort(sc.RemoteAddr().String())
		if ip != src || port != "4321" {
			t.Fatalf("remote %s, want %s:4321", sc.RemoteAddr(), src)
		}
		line, err := bufio.NewReader(sc).ReadString('\n')
		if err != nil || line != "{\"id\":1}\n" {
			t.Fatalf("first line %q, %v", line, err)
		}
		sc.Close()
	}
}

// From a source that is not trusted, a header is not believed: the connection passes as it is.
func TestProxyV2UntrustedPassesThrough(t *testing.T) {
	pl, _ := listenProxy(t, "192.0.2.0/24")
	c, err := net.Dial("tcp", pl.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write(proxyV2Header(net.ParseIP("203.0.113.7"), 1, 0))
	sc := acceptOne(t, pl)
	defer sc.Close()
	if ip, _, _ := net.SplitHostPort(sc.RemoteAddr().String()); ip != "127.0.0.1" {
		t.Fatalf("remote %s, want the real 127.0.0.1", sc.RemoteAddr())
	}
}

// A trusted source without a header is hung up on, and a silent one does not hold up the others.
func TestProxyV2TrustedWithoutHeader(t *testing.T) {
	pl, rej := listenProxy(t, "127.0.0.1")
	silent, err := net.Dial("tcp", pl.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	bad, err := net.Dial("tcp", pl.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Close()
	bad.Write([]byte("{\"id\":1,\"method\":\"mining.subscribe\"}\n"))
	select {
	case <-rej:
	case <-time.After(3 * time.Second):
		t.Fatal("a connection without a header was not rejected")
	}
	good, err := net.Dial("tcp", pl.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer good.Close()
	good.Write(proxyV2Header(net.ParseIP("198.51.100.9"), 9, 0))
	sc := acceptOne(t, pl)
	defer sc.Close()
	if ip, _, _ := net.SplitHostPort(sc.RemoteAddr().String()); ip != "198.51.100.9" {
		t.Fatalf("remote %s", sc.RemoteAddr())
	}
}

func TestParseTrustedCIDRs(t *testing.T) {
	p, err := ParseTrustedCIDRs(" 108.181.0.0/16, 10.0.0.5 ,::ffff:1.2.3.4")
	if err != nil || len(p) != 3 {
		t.Fatalf("%v %v", p, err)
	}
	if !p[2].Contains(netip.MustParseAddr("1.2.3.4")) || p[1].Bits() != 32 {
		t.Fatalf("%v", p)
	}
	for _, bad := range []string{"", "nonsense", "10.0.0.0/99"} {
		if _, err := ParseTrustedCIDRs(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

// Close unblocks Accept.
func TestProxyListenerClose(t *testing.T) {
	pl, _ := listenProxy(t, "127.0.0.1")
	done := make(chan error, 1)
	go func() { _, err := pl.Accept(); done <- err }()
	time.Sleep(50 * time.Millisecond)
	pl.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Accept returned no error after Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Accept still blocked after Close")
	}
}
