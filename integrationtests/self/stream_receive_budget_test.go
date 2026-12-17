package self_test

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/oninescom/quic-go"
	"github.com/stretchr/testify/require"
)

func TestStreamBudgetProgressWithStalledPeer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// Three 1 KiB slots plus a 3 KiB shared pool. The first reader
	// deliberately holds all shared credit while the second reader drains.
	cfg := &quic.Config{
		MaxIncomingStreams: 2, MaxIncomingUniStreams: -1,
		InitialStreamReceiveWindow: 1024, MaxStreamReceiveWindow: 4096,
		InitialConnectionReceiveWindow: 8192, MaxConnectionReceiveWindow: 8192,
	}
	cfg.SetStreamReceiveBudget(1, 4096)
	ln, err := quic.ListenAddr("127.0.0.1:0", getTLSConfig(), getQuicConfig(cfg))
	require.NoError(t, err)
	defer ln.Close()
	client, err := quic.DialAddr(ctx, ln.Addr().String(), getTLSClientConfig(), getQuicConfig(nil))
	require.NoError(t, err)
	defer client.CloseWithError(0, "")
	server, err := ln.Accept(ctx)
	require.NoError(t, err)
	defer server.CloseWithError(0, "")

	data := PRData[:32<<10]
	sent := make(chan error, 2)
	open := func() *quic.Stream {
		tx, err := client.OpenStreamSync(ctx)
		require.NoError(t, err)
		go func() {
			_, err := tx.Write(data)
			if err == nil {
				err = tx.Close()
			}
			sent <- err
		}()
		rx, err := server.AcceptStream(ctx)
		require.NoError(t, err)
		deadline, _ := ctx.Deadline()
		require.NoError(t, rx.SetReadDeadline(deadline))
		return rx
	}
	slow := open()
	_, err = slow.Peek(make([]byte, 1024))
	require.NoError(t, err)
	_, err = io.CopyN(io.Discard, slow, 1024)
	require.NoError(t, err)
	_, err = slow.Peek(make([]byte, 4096))
	require.NoError(t, err)

	got, err := io.ReadAll(open())
	require.NoError(t, err)
	require.Equal(t, data, got)
	got, err = io.ReadAll(slow)
	require.NoError(t, err)
	require.Equal(t, data[1024:], got)
	for range 2 {
		require.NoError(t, <-sent)
	}
}
