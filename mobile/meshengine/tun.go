package meshengine

import (
	"io"
	"os"
	"sync"

	"github.com/tailscale/wireguard-go/tun"
)

// A fixed ring owns all packet storage; neither congestion nor reconnects grow
// a sync.Pool. Both directions together reserve less than BufferLimit.
type packetQueue struct {
	mu          sync.Mutex
	ready       *sync.Cond
	slots       [QueueDepth][MTU]byte
	sizes       [QueueDepth]int
	head, count int
	closed      bool
}

func newQueue() *packetQueue {
	q := new(packetQueue)
	q.ready = sync.NewCond(&q.mu)
	return q
}

func (q *packetQueue) put(p []byte, wait bool) error {
	if len(p) == 0 || len(p) > MTU {
		return ErrPacket
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.count == QueueDepth && !q.closed {
		if !wait {
			return ErrWouldBlock
		}
		q.ready.Wait()
	}
	if q.closed {
		return ErrClosed
	}
	i := (q.head + q.count) % QueueDepth
	q.sizes[i] = copy(q.slots[i][:], p)
	q.count++
	q.ready.Broadcast()
	return nil
}

func (q *packetQueue) get(dst []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.count == 0 && !q.closed {
		q.ready.Wait()
	}
	if q.closed {
		return 0, ErrClosed
	}
	n := q.sizes[q.head]
	if len(dst) < n {
		return 0, io.ErrShortBuffer
	}
	copy(dst, q.slots[q.head][:n])
	clear(q.slots[q.head][:])
	q.head = (q.head + 1) % QueueDepth
	q.count--
	q.ready.Broadcast()
	return n, nil
}

func (q *packetQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	clear(q.slots[:])
	q.count = 0
	q.ready.Broadcast()
}

// packetTUN is both the fake TUN and the platform adapter. A platform feeds
// outbound plaintext through Engine.WritePacket and drains inbound plaintext
// through Engine.ReadPacket; no OS TUN or DNS configuration is opened here.
type packetTUN struct {
	out, in *packetQueue
	events  chan tun.Event
	once    sync.Once
}

func newTUN() *packetTUN {
	t := &packetTUN{out: newQueue(), in: newQueue(), events: make(chan tun.Event, 1)}
	t.events <- tun.EventUp
	return t
}
func (*packetTUN) File() *os.File             { return nil }
func (*packetTUN) MTU() (int, error)          { return MTU, nil }
func (*packetTUN) Name() (string, error)      { return "mobile", nil }
func (*packetTUN) BatchSize() int             { return 1 }
func (t *packetTUN) Events() <-chan tun.Event { return t.events }
func (t *packetTUN) Read(slab []byte, packets []tun.ReadPacket) (int, error) {
	if len(packets) < 1 || len(slab) < 2*tun.ReadPacketSpacing {
		return 0, io.ErrShortBuffer
	}
	n, err := t.out.get(slab[tun.ReadPacketSpacing : len(slab)-tun.ReadPacketSpacing])
	if err != nil {
		return 0, err
	}
	packets[0] = tun.ReadPacket{Offset: tun.ReadPacketSpacing, Size: n}
	return 1, nil
}
func (t *packetTUN) Write(bufs [][]byte, offset int) (int, error) {
	for i, b := range bufs {
		if offset < 0 || offset >= len(b) {
			return i, ErrPacket
		}
		if err := t.in.put(b[offset:], true); err != nil {
			return i, err
		}
	}
	return len(bufs), nil
}
func (t *packetTUN) Close() error {
	t.once.Do(func() { t.out.close(); t.in.close(); close(t.events) })
	return nil
}

var _ tun.Device = (*packetTUN)(nil)
