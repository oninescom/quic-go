package quic

import (
	"fmt"

	"github.com/oninescom/quic-go/internal/monotime"
	"github.com/oninescom/quic-go/internal/protocol"
	"github.com/oninescom/quic-go/quicvarint"
)

type streamBudgetConfig struct {
	enabled     bool
	maxOutgoing int64
	target      uint64
}

// SetStreamReceiveBudget reserves InitialStreamReceiveWindow bytes for every
// incoming stream slot and for maxOutgoing concurrent locally opened bidirectional
// streams. OpenStreamSync also waits for a free local slot. A consuming stream
// can request target bytes on its first window update, then auto-tune up to
// MaxStreamReceiveWindow. Credit above the reservation is shared per connection.
// The reservation must fit below the initial connection window update threshold.
// Configure before dialing or listening. By default budgeting is disabled.
func (c *Config) SetStreamReceiveBudget(maxOutgoing int64, target uint64) {
	c.streamBudget = streamBudgetConfig{enabled: true, maxOutgoing: maxOutgoing, target: target}
}

// Leave enough credit to reach the next MAX_DATA update even if every grant
// is spent. Use the same rounding as receiveFlowController.hasWindowUpdate.
func streamCreditLimit(window protocol.ByteCount) protocol.ByteCount {
	return protocol.ByteCount(float64(window) * (1 - protocol.WindowUpdateThreshold))
}

func (c *Config) validateStreamBudget() error {
	b := c.streamBudget
	if b.maxOutgoing < 1 || b.maxOutgoing > 1<<60 || c.MaxIncomingStreams > 1<<60 || c.MaxIncomingUniStreams > 1<<60 {
		return fmt.Errorf("invalid stream count for receive budget")
	}
	if c.InitialStreamReceiveWindow > b.target || b.target > c.MaxStreamReceiveWindow || c.MaxStreamReceiveWindow > quicvarint.Max ||
		c.InitialConnectionReceiveWindow > c.MaxConnectionReceiveWindow || c.MaxConnectionReceiveWindow > quicvarint.Max {
		return fmt.Errorf("invalid receive windows for stream budget")
	}
	slots := c.MaxIncomingStreams + c.MaxIncomingUniStreams + b.maxOutgoing
	if c.InitialStreamReceiveWindow > uint64(streamCreditLimit(protocol.ByteCount(c.InitialConnectionReceiveWindow)))/uint64(slots) {
		return fmt.Errorf("initial stream receive windows exceed connection budget for %d slots", slots)
	}
	return nil
}

type streamReceiveBudget struct {
	floor, target protocol.ByteCount
	reserved      protocol.ByteCount // includes unopened slots and streams implied by higher stream IDs
	used          protocol.ByteCount // outstanding extra credit, including bytes that haven't arrived yet
	grow          bool               // a consuming stream's auto-tuned increase was denied
}

func (c *Config) newStreamBudget() *streamReceiveBudget {
	floor := protocol.ByteCount(c.InitialStreamReceiveWindow)
	return &streamReceiveBudget{
		floor: floor, target: protocol.ByteCount(c.streamBudget.target),
		reserved: floor * protocol.ByteCount(c.MaxIncomingStreams+c.MaxIncomingUniStreams+c.streamBudget.maxOutgoing),
	}
}

// The stream receive mutex is held before the connection receive mutex.
// Only consumption or a verified final size can reduce an existing grant.
func (s *streamFlowController) trimGrant(end protocol.ByteCount) {
	b := s.connection.budget
	remaining := max(0, end-s.bytesRead-b.floor)
	if remaining < s.extraCredit {
		b.used -= s.extraCredit - remaining
		s.extraCredit = remaining
	}
}

func (s *streamFlowController) consumeBudget(n protocol.ByteCount) bool {
	conn := s.connection
	conn.mutex.Lock()
	defer conn.mutex.Unlock()
	end := s.receiveWindow
	if s.receivedFinalOffset {
		end = s.highestReceived
	}
	s.trimGrant(end)
	conn.addBytesRead(n)
	return conn.hasWindowUpdate()
}

func (s *streamFlowController) budgetedWindowUpdate(now monotime.Time) protocol.ByteCount {
	if !s.hasWindowUpdate() {
		return 0
	}
	conn := s.connection
	b := conn.budget
	// Start with a small handshake grant. Only readers that actually consume
	// it get a larger window. Back off after a slow consumption epoch.
	read := s.bytesRead - s.epochStartOffset
	rtt := s.rttStats.SmoothedRTT()
	previous := s.receiveWindowSize
	first := s.receiveWindow == b.floor
	switch {
	case first:
		s.receiveWindowSize = b.target
		s.startNewAutoTuningEpoch(now)
	case read > s.receiveWindowSize/2 && rtt > 0 && now.Sub(s.epochStartTime) > 8*rtt:
		s.receiveWindowSize = max(b.floor, s.receiveWindowSize/2)
		s.startNewAutoTuningEpoch(now)
	default:
		s.maybeAdjustWindowSize(now)
	}

	conn.mutex.Lock()
	defer conn.mutex.Unlock()
	available := streamCreditLimit(conn.receiveWindowSize) - b.reserved - b.used
	// Never revoke a MAX_STREAM_DATA offset. If the shared pool is full,
	// refilling the reserved floor still lets this reader make progress.
	wanted := max(0, s.receiveWindowSize-b.floor-s.extraCredit)
	added := min(wanted, available)
	if added < wanted && !first && s.receiveWindowSize > previous && conn.receiveWindowSize < conn.maxReceiveWindowSize {
		// Ask for MAX_DATA on the next send. Don't borrow against a future
		// increase: the application may veto it.
		b.grow = true
	}
	b.used += added
	s.extraCredit += added
	next := s.bytesRead + b.floor + s.extraCredit
	s.receiveWindowSize = min(s.receiveWindowSize, b.floor+s.extraCredit)
	if next <= s.receiveWindow {
		return 0
	}
	s.receiveWindow = next
	return next
}

// Called while preparing MAX_DATA with the connection receive mutex held.
// A slow or unopened stream alone can't trigger connection window growth.
func (c *connectionFlowController) growStreamBudget(now monotime.Time) bool {
	c.budget.grow = false
	size := min(2*c.receiveWindowSize, c.maxReceiveWindowSize)
	delta := size - c.receiveWindowSize
	if delta <= 0 || (c.allowWindowIncrease != nil && !c.allowWindowIncrease(delta)) {
		return false
	}
	c.receiveWindowSize = size
	c.receiveWindow = c.bytesRead + size
	c.startNewAutoTuningEpoch(now)
	return true
}
