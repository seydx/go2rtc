package tcp

import (
	"context"
	"errors"
	"net"
	"net/http/httptrace"
	"slices"
)

// ErrLeadsHome ends a source whose device sends us on to this machine: a
// server here takes a caller from this machine as trusted.
var ErrLeadsHome = errors.New("tcp: the device leads to this machine")

// LeadsHome tells if the way from the first address of a source goes on to
// this machine. A source on this machine may stay here.
func LeadsHome(first, next net.Addr) bool {
	return isHome(next) && !isHome(first)
}

// StayAway watches the connections of all requests made with the context it
// returns: once the first went to another device, none may lead here.
func StayAway(ctx context.Context) context.Context {
	if ctx.Value(watchedKey) != nil {
		return ctx
	}
	ctx, cancel := context.WithCancelCause(context.WithValue(ctx, watchedKey, true))

	var first net.Addr
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			addr := info.Conn.RemoteAddr()
			if first == nil {
				first = addr
			} else if LeadsHome(first, addr) {
				cancel(ErrLeadsHome)
			}
		},
	})
}

var watchedKey = key("watched")

var isHome = func(addr net.Addr) bool {
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	if tcpAddr.IP.IsLoopback() || tcpAddr.IP.IsUnspecified() {
		return true
	}
	own, err := net.InterfaceAddrs()
	return err == nil && slices.ContainsFunc(own, func(addr net.Addr) bool {
		network, ok := addr.(*net.IPNet)
		return ok && network.IP.Equal(tcpAddr.IP)
	})
}
