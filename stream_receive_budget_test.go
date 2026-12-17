package quic

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/oninescom/quic-go/internal/monotime"
	"github.com/oninescom/quic-go/internal/protocol"
	"github.com/oninescom/quic-go/internal/utils"
	"github.com/oninescom/quic-go/internal/wire"
	"github.com/stretchr/testify/require"
)

func TestStreamBudgetValidation(t *testing.T) {
	config := &Config{
		MaxIncomingStreams: 2, MaxIncomingUniStreams: 1,
		InitialStreamReceiveWindow: 100, MaxStreamReceiveWindow: 300,
		InitialConnectionReceiveWindow: 800, MaxConnectionReceiveWindow: 1600,
	}
	require.False(t, populateConfig(config).streamBudget.enabled)
	config.SetStreamReceiveBudget(3, 300)
	require.NoError(t, validateConfig(config))
	require.EqualValues(t, 600, populateConfig(config.Clone()).newStreamBudget().reserved)
	for _, tc := range []struct {
		count  int64
		target uint64
	}{
		{4, 300}, {0, 300}, {1, 99}, {1, 301}, {1 << 60, 200},
	} {
		c := config.Clone()
		c.SetStreamReceiveBudget(tc.count, tc.target)
		require.Error(t, validateConfig(c))
	}
	config.InitialConnectionReceiveWindow = 799
	require.Error(t, validateConfig(config))
}

func newBudgetControllers(n int) (*connectionFlowController, []*streamFlowController) {
	rtt := utils.NewRTTStats()
	rtt.UpdateRTT(time.Second, 0)
	conn := newConnectionFlowController(800, 800, nil, rtt, utils.DefaultLogger)
	conn.budget = &streamReceiveBudget{floor: 100, target: 500, reserved: 100 * protocol.ByteCount(n)}
	streams := make([]*streamFlowController, n)
	for i := range streams {
		streams[i] = newStreamFlowController(protocol.StreamID(4*i), conn, 100, 600, 0, rtt, utils.DefaultLogger)
	}
	return conn, streams
}

func TestStreamBudgetStalledReaderAndRecovery(t *testing.T) {
	conn, streams := newBudgetControllers(2)
	slow, fast := streams[0], streams[1]
	now := monotime.Now()
	require.NoError(t, slow.UpdateHighestReceived(25, false, now))
	slow.AddBytesRead(25)
	require.EqualValues(t, 525, slow.GetWindowUpdate(now))
	// The 400 extra bytes count even before a packet carrying them arrives.
	require.EqualValues(t, 400, conn.budget.used)
	require.Zero(t, slow.GetWindowUpdate(now))
	for i := 1; i <= 6; i++ {
		end := protocol.ByteCount(i * 100)
		require.NoError(t, fast.UpdateHighestReceived(end, false, now))
		fast.AddBytesRead(100)
		require.Equal(t, end+100, fast.GetWindowUpdate(now))
		conn.GetWindowUpdate(now)
		require.EqualValues(t, 400, conn.budget.used)
	}
	require.NoError(t, slow.UpdateHighestReceived(525, false, now))
	slow.AddBytesRead(300)
	require.EqualValues(t, 100, conn.budget.used)
	require.EqualValues(t, 575, slow.GetWindowUpdate(now.Add(10*time.Second)))
	require.EqualValues(t, 150, conn.budget.used)
	// FIN releases unspendable credit but retains the unread prefix.
	require.NoError(t, slow.UpdateHighestReceived(525, true, now))
	require.EqualValues(t, 100, conn.budget.used)
	slow.AddBytesRead(200)
	require.Zero(t, conn.budget.used)
	require.Zero(t, slow.GetWindowUpdate(now))
}

func TestStreamBudgetGrowthRequiresConsumptionAndApproval(t *testing.T) {
	for _, allow := range []bool{false, true} {
		conn, streams := newBudgetControllers(2)
		conn.maxReceiveWindowSize = 1400
		calls := 0
		conn.allowWindowIncrease = func(delta protocol.ByteCount) bool {
			calls++
			require.EqualValues(t, 600, delta)
			return allow
		}
		now := monotime.Now()
		for _, s := range streams {
			require.NoError(t, s.UpdateHighestReceived(25, false, now))
			s.AddBytesRead(25)
			s.GetWindowUpdate(now)
		}
		// First grants alone cannot increase MAX_DATA.
		require.Zero(t, conn.GetWindowUpdate(now))
		require.Zero(t, calls)
		reader := streams[1]
		require.NoError(t, reader.UpdateHighestReceived(100, false, now))
		reader.AddBytesRead(75)
		require.EqualValues(t, 200, reader.GetWindowUpdate(now))
		require.Zero(t, reader.extraCredit)
		update := conn.GetWindowUpdate(now)
		require.Equal(t, 1, calls)
		require.NoError(t, reader.UpdateHighestReceived(200, false, now))
		reader.AddBytesRead(100)
		next := reader.GetWindowUpdate(now)
		if allow {
			require.EqualValues(t, 1525, update)
			require.EqualValues(t, 400, next)
		} else {
			require.Zero(t, update)
			require.EqualValues(t, 300, next)
		}
		require.LessOrEqual(t, conn.budget.used+conn.budget.reserved, streamCreditLimit(conn.receiveWindowSize))
	}
}

func TestStreamBudgetConcurrentGrantsAndReset(t *testing.T) {
	conn, streams := newBudgetControllers(4)
	now := monotime.Now()
	var wg sync.WaitGroup
	for _, s := range streams {
		require.NoError(t, s.UpdateHighestReceived(25, false, now))
		wg.Go(func() {
			s.AddBytesRead(25)
			s.GetWindowUpdate(now)
		})
	}
	wg.Wait()
	var granted protocol.ByteCount
	for _, s := range streams {
		granted += s.receiveWindow - s.bytesRead
		require.GreaterOrEqual(t, s.receiveWindow-s.bytesRead, conn.budget.floor)
	}
	require.EqualValues(t, 600, granted)
	require.EqualValues(t, 200, conn.budget.used)
	for _, s := range streams {
		require.NoError(t, s.UpdateHighestReceived(s.receiveWindow, true, now))
		s.Abandon()
		s.Abandon()
	}
	require.Zero(t, conn.budget.used)
	require.Equal(t, conn.highestReceived, conn.bytesRead)
	require.EqualValues(t, 1500, conn.GetWindowUpdate(now))
}

func TestStreamBudgetOutgoingLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newOutgoingStreamsMap(protocol.StreamTypeBidi, func(id protocol.StreamID) *mockStream { return &mockStream{id: id} },
			func(wire.Frame) { t.Error("local limit sent STREAMS_BLOCKED") }, protocol.PerspectiveClient)
		m.localLimit = 1
		m.SetMaxStream(protocol.MaxStreamID)
		first, err := m.OpenStream()
		require.NoError(t, err)
		_, err = m.OpenStream()
		require.ErrorAs(t, err, new(*StreamLimitReachedError))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { _, err := m.OpenStreamSync(ctx); done <- err }()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		go func() { _, err := m.OpenStreamSync(t.Context()); done <- err }()
		synctest.Wait()
		require.Empty(t, done)
		require.NoError(t, m.DeleteStream(first.id))
		require.NoError(t, <-done)
	})
}
