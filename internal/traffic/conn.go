package traffic

import (
	"errors"
	"fmt"
	"net"
	"sync/atomic"
)

// FormatBytes renders a byte count with binary units (e.g. "1.50 GiB").
func FormatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// WrapConn counts bytes on a node connection and cuts it once the node is
// blocked by quota. The wrapper deliberately does not expose Upstream(), so
// zero-copy fast paths cannot bypass accounting.
func WrapConn(conn net.Conn, c *Counter) net.Conn {
	if conn == nil || c == nil {
		return conn
	}
	return &countedConn{Conn: conn, c: c}
}

type countedConn struct {
	net.Conn
	c      *Counter
	closed atomic.Bool
}

func (cc *countedConn) Read(b []byte) (int, error) {
	if cc.c.Blocked() {
		_ = cc.Close()
		return 0, ErrQuotaExceeded
	}
	n, err := cc.Conn.Read(b)
	if n > 0 {
		cc.c.AddDown(int64(n))
	}
	return n, err
}

func (cc *countedConn) Write(b []byte) (int, error) {
	if cc.c.Blocked() {
		_ = cc.Close()
		return 0, ErrQuotaExceeded
	}
	n, err := cc.Conn.Write(b)
	if n > 0 {
		cc.c.AddUp(int64(n))
	}
	return n, err
}

func (cc *countedConn) Close() error {
	if cc.closed.Swap(true) {
		return nil
	}
	return cc.Conn.Close()
}

func (cc *countedConn) CloseWrite() error {
	if cw, ok := cc.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.ErrUnsupported
}

func (cc *countedConn) CloseRead() error {
	if cr, ok := cc.Conn.(interface{ CloseRead() error }); ok {
		return cr.CloseRead()
	}
	return errors.ErrUnsupported
}

// WrapPacketConn counts bytes on a node packet connection.
func WrapPacketConn(conn net.PacketConn, c *Counter) net.PacketConn {
	if conn == nil || c == nil {
		return conn
	}
	return &countedPacketConn{PacketConn: conn, c: c}
}

type countedPacketConn struct {
	net.PacketConn
	c *Counter
}

func (pc *countedPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	if pc.c.Blocked() {
		_ = pc.PacketConn.Close()
		return 0, nil, ErrQuotaExceeded
	}
	n, addr, err := pc.PacketConn.ReadFrom(b)
	if n > 0 {
		pc.c.AddDown(int64(n))
	}
	return n, addr, err
}

func (pc *countedPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if pc.c.Blocked() {
		_ = pc.PacketConn.Close()
		return 0, ErrQuotaExceeded
	}
	n, err := pc.PacketConn.WriteTo(b, addr)
	if n > 0 {
		pc.c.AddUp(int64(n))
	}
	return n, err
}
