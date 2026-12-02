package server

import (
	"context"
	"net"

	"github.com/Microsoft/go-winio"
	"github.com/google/uuid"
)

func listenChatBroker() (net.Listener, string, func(), error) {
	endpoint := `\\.\pipe\t3-token-` + uuid.NewString()
	l, err := winio.ListenPipe(endpoint, &winio.PipeConfig{SecurityDescriptor: "D:P(A;;GA;;;OW)"})
	if err != nil {
		return nil, "", nil, err
	}
	return l, endpoint, func() { _ = l.Close() }, nil
}
func dialChatBroker(ctx context.Context, path string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, path)
}
