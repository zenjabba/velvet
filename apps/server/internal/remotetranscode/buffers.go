package remotetranscode

import (
	"context"
	"net"
)

// sourceSocketBuffer bounds the kernel socket buffers on the source path: the
// source server's sends, the relay's receives from it and the relay's sends
// to FFmpeg. When FFmpeg seeks it drops its connection, and whatever those
// buffers held was read from the source for nothing. TCP autotuning lets a
// fast connection queue several megabytes in each; bounded, a dropped
// connection wastes at most a few hundred kilobytes per buffer. 512 KiB still
// carries more than a gigabit LAN at its round-trip times.
const sourceSocketBuffer = 512 << 10

// boundedSendListener accepts TCP connections with their send buffer bounded.
type boundedSendListener struct {
	net.Listener
	size int
}

func (listener boundedSendListener) Accept() (net.Conn, error) {
	conn, err := listener.Listener.Accept()
	if err == nil {
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetWriteBuffer(listener.size)
		}
	}
	return conn, err
}

// boundedReceiveDial dials with dialer and bounds each TCP connection's
// receive buffer.
func boundedReceiveDial(dialer *net.Dialer, size int) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, address)
		if err == nil {
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetReadBuffer(size)
			}
		}
		return conn, err
	}
}
