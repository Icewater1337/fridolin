package testutil

import (
	"net"
	"time"
)

// SlowLine is ln with connections that send only perSecond bytes a second,
// with little of it buffered on the way. What they receive is not slowed.
func SlowLine(ln net.Listener, perSecond int) net.Listener {
	return slowLine{Listener: ln, perSecond: perSecond}
}

type slowLine struct {
	net.Listener
	perSecond int
}

func (l slowLine) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &slowConn{Conn: c, perSecond: l.perSecond}, nil
}

type slowConn struct {
	net.Conn
	perSecond int
}

func (c *slowConn) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		k, err := c.Conn.Write(p[:min(len(p), 16<<10)])
		n, p = n+k, p[k:]
		if err != nil {
			return n, err
		}
		time.Sleep(time.Duration(k) * time.Second / time.Duration(c.perSecond))
	}
	return n, nil
}
