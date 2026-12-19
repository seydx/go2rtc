package core

import (
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

// pkg/h264 registers the real codec but core can't import it, so the tests
// use a stub: a frame or the RTP packet starting it is a keyframe when its
// payload starts with 'K', and an RTP frame ends with the marker bit.
func init() {
	RegisterGopCodec(CodecH264, func(payload []byte) bool {
		return len(payload) > 0 && payload[0] == 'K'
	}, func(_ *Codec, handler HandlerFunc) HandlerFunc {
		var buf []byte
		return func(packet *Packet) {
			if packet.Version == RTPPacketVersionAVC {
				handler(packet)
				return
			}
			buf = append(buf, packet.Payload...)
			if packet.Marker {
				handler(&Packet{Header: rtp.Header{Timestamp: packet.Timestamp}, Payload: buf})
				buf = nil
			}
		}
	}, func(payload []byte) bool {
		return len(payload) > 0 && payload[0] == 'K'
	})
}

func avcFrame(payload string, ts uint32) *Packet {
	return &Packet{Header: rtp.Header{Timestamp: ts}, Payload: []byte(payload)}
}

func rtpFragment(payload string, ts uint32, seq uint16, marker bool) *Packet {
	return &Packet{
		Header:  rtp.Header{Version: 2, Marker: marker, SequenceNumber: seq, Timestamp: ts},
		Payload: []byte(payload),
	}
}

func payloads(packets []*Packet) []string {
	s := make([]string, len(packets))
	for i, p := range packets {
		s[i] = string(p.Payload)
	}
	return s
}

func TestGopCacheAVCC(t *testing.T) {
	cache := NewGopCache(&Codec{Name: CodecH264, PayloadType: PayloadTypeRAW})
	require.NotNil(t, cache)

	// nothing is decodable before the first keyframe
	cache.Input(avcFrame("P", 0))
	frames, _ := cache.Snapshot()
	require.Nil(t, frames)

	cache.Input(avcFrame("K1", 100))
	cache.Input(avcFrame("P1", 200))
	cache.Input(avcFrame("P2", 300))
	frames, pending := cache.Snapshot()
	require.Equal(t, []string{"K1", "P1", "P2"}, payloads(frames))
	require.Empty(t, pending)

	// next keyframe starts a new GOP and must not touch an older snapshot
	cache.Input(avcFrame("K2", 400))
	cache.Input(avcFrame("P3", 500))
	require.Equal(t, []string{"K1", "P1", "P2"}, payloads(frames))
	frames, _ = cache.Snapshot()
	require.Equal(t, []string{"K2", "P3"}, payloads(frames))

	cache.Clear()
	frames, _ = cache.Snapshot()
	require.Nil(t, frames)

	require.Nil(t, NewGopCache(&Codec{Name: CodecOpus}))
}

func TestGopCacheRTP(t *testing.T) {
	cache := NewGopCache(&Codec{Name: CodecH264, PayloadType: 96})
	require.NotNil(t, cache)

	cache.Input(rtpFragment("K", 100, 1, false))
	cache.Input(rtpFragment("1", 100, 2, true))
	cache.Input(rtpFragment("P", 200, 3, false))

	frames, pending := cache.Snapshot()
	require.Equal(t, []string{"K1"}, payloads(frames))
	require.Equal(t, []string{"P"}, payloads(pending))
	require.Equal(t, uint8(2), pending[0].Version)

	// completing the frame moves it from pending to frames
	cache.Input(rtpFragment("1", 200, 4, true))
	frames, pending = cache.Snapshot()
	require.Equal(t, []string{"K1", "P1"}, payloads(frames))
	require.Empty(t, pending)
}

// The cache reuses its buffers, a sender may still be replaying a snapshot
func TestGopCacheSnapshotOutlivesReuse(t *testing.T) {
	cache := NewGopCache(&Codec{Name: CodecH264, PayloadType: 96})
	cache.Input(rtpFragment("K", 100, 1, false))
	cache.Input(rtpFragment("1", 100, 2, true))
	cache.Input(rtpFragment("P", 200, 3, false))
	frames, pending := cache.Snapshot()

	cache.Input(rtpFragment("2", 200, 4, true))
	cache.Input(rtpFragment("Z", 300, 5, false))
	cache.Input(rtpFragment("9", 300, 6, true))
	cache.Input(rtpFragment("K", 400, 7, false))
	cache.Input(rtpFragment("8", 400, 8, true))
	cache.Input(rtpFragment("Y", 500, 9, false))

	require.Equal(t, []string{"K1"}, payloads(frames))
	require.Equal(t, []string{"P"}, payloads(pending))

	frames, pending = cache.Snapshot()
	require.Equal(t, []string{"K8"}, payloads(frames))
	require.Equal(t, []string{"Y"}, payloads(pending))
	require.Equal(t, uint32(400), frames[0].Timestamp)
	require.Equal(t, uint16(9), pending[0].SequenceNumber)
}

// nothing before the first keyframe is replayed, a stream without IDR frames
// must not pile up fragments
func TestGopCachePendingHoldsOneFrame(t *testing.T) {
	cache := NewGopCache(&Codec{Name: CodecH264, PayloadType: 96})
	fragment := string(make([]byte, 1000))
	for i := range 200 {
		cache.Input(rtpFragment("P"+fragment, uint32(i), uint16(2*i), false))
		cache.Input(rtpFragment(fragment, uint32(i), uint16(2*i+1), true))
	}
	require.Less(t, cap(cache.pending.data), 8*1024)

	cache.Input(rtpFragment("K", 1000, 400, false))
	cache.Input(rtpFragment("1", 1000, 401, true))
	cache.Input(rtpFragment("P", 2000, 402, false))
	frames, pending := cache.Snapshot()
	require.Equal(t, []string{"K1"}, payloads(frames))
	require.Equal(t, []string{"P"}, payloads(pending))
}

// one GOP far bigger than the usual, lost keyframes for example, must not
// keep its memory for the life of the stream
func TestGopCacheShrinksAfterOutlierGop(t *testing.T) {
	cache := NewGopCache(&Codec{Name: CodecH264, PayloadType: PayloadTypeRAW})
	var ts uint32
	gop := func(frames int) {
		for i := range frames {
			frame := avcFrame(string(make([]byte, 1000)), ts)
			frame.Payload[0] = 'P'
			if i == 0 {
				frame.Payload[0] = 'K'
			}
			cache.Input(frame)
			ts += 3600
		}
	}

	gop(50)
	gop(500)
	require.Greater(t, cap(cache.frames.data), 400*1000)

	gop(50)
	gop(50)
	require.LessOrEqual(t, cap(cache.frames.data), 2*50*1000)

	frames, _ := cache.Snapshot()
	require.Len(t, frames, 50)
	require.Equal(t, byte('K'), frames[0].Payload[0])
	require.Len(t, frames[49].Payload, 1000)
}

func TestGopCacheClonesPayload(t *testing.T) {
	cache := NewGopCache(&Codec{Name: CodecH264, PayloadType: PayloadTypeRAW})
	packet := avcFrame("K1", 100)
	cache.Input(packet)
	packet.Payload[0] = 'X' // producer reuses its buffer

	frames, _ := cache.Snapshot()
	require.Equal(t, "K1", string(frames[0].Payload))
}

func TestReplayGOP(t *testing.T) {
	frames := []*Packet{avcFrame("K", 3600), avcFrame("P1", 7200), avcFrame("P2", 10800)}
	pending := []*Packet{rtpFragment("P3", 14400, 9, false)}

	var out []*Packet
	replayGOP(frames, pending, func(p *Packet) { out = append(out, p) }, func() bool { return false })

	require.Equal(t, []string{"K", "P1", "P2", "P3"}, payloads(out))
	// frames are re-timed to the replay pacing, ending at the last frame's
	// original timestamp; pending fragments keep theirs
	step := uint32(gopReplayMinInterval * videoClockRate / time.Second)
	require.Equal(t, uint32(10800-2*step), out[0].Timestamp)
	require.Equal(t, uint32(10800-step), out[1].Timestamp)
	require.Equal(t, uint32(10800), out[2].Timestamp)
	require.Equal(t, uint32(14400), out[3].Timestamp)
	// cached packets are never handed out directly
	require.NotSame(t, frames[0], out[0])
	require.NotSame(t, pending[0], out[3])
}

func TestReplayGaps(t *testing.T) {
	frame := func(size int) *Packet {
		return &Packet{Payload: make([]byte, size)}
	}

	// a frame waits its time at gopReplayByteRate, within the two bounds
	gaps := replayGaps([]*Packet{frame(250_000), frame(5_000), frame(30_000), frame(60_000), frame(5_000)})
	require.Equal(t, []time.Duration{
		gopReplayInterval,
		gopReplayMinInterval,
		6 * time.Millisecond,
		gopReplayInterval,
	}, gaps)
	require.Equal(t, 30*time.Millisecond, replayLength([]*Packet{frame(250_000), frame(5_000), frame(30_000), frame(60_000), frame(5_000)}))

	require.Nil(t, replayGaps([]*Packet{frame(250_000)}))
	require.Zero(t, replayLength(nil))

	// heavy frames past the budget are squeezed toward it
	heavy := make([]*Packet, 201)
	for i := range heavy {
		heavy[i] = frame(100_000)
	}
	require.Equal(t, gopReplayBudget, replayLength(heavy))
}

func TestReplayGOPStopsWhenClosed(t *testing.T) {
	frames := []*Packet{avcFrame("K", 100), avcFrame("P1", 200)}

	var n int
	replayGOP(frames, nil, func(*Packet) { n++ }, func() bool { return n > 0 })
	require.Equal(t, 1, n)
}

func TestReplayGOPPacing(t *testing.T) {
	long := make([]*Packet, 300)
	for i := range long {
		long[i] = avcFrame("P", uint32(i)*3600)
	}
	long[0].Payload[0] = 'K'

	start := time.Now()
	replayGOP(long, nil, func(*Packet) {}, func() bool { return false })
	elapsed := time.Since(start)

	// a long GOP is replayed faster than gopReplayInterval per frame...
	require.Less(t, elapsed, time.Duration(len(long))*gopReplayInterval)
	// ...but never faster than gopReplayMinInterval per frame
	require.GreaterOrEqual(t, elapsed, time.Duration(len(long)-1)*gopReplayMinInterval)
}

func newVideoReceiver() *Receiver {
	return NewReceiver(nil, &Codec{Name: CodecH264, ClockRate: 90000, PayloadType: PayloadTypeRAW})
}

func collect(t *testing.T, recv chan *Packet, n int) []*Packet {
	var out []*Packet
	for len(out) < n {
		select {
		case p := <-recv:
			out = append(out, p)
		case <-time.After(5 * time.Second):
			t.Fatalf("got %d of %d packets", len(out), n)
		}
	}
	return out
}

func TestSenderReplaysGOP(t *testing.T) {
	receiver := newVideoReceiver()
	receiver.SetupGOP()
	receiver.Input(avcFrame("K", 90000))
	receiver.Input(avcFrame("P1", 93600))

	recv := make(chan *Packet, 16)
	sender := NewSender(nil, receiver.Codec)
	sender.Output = func(p *Packet) { recv <- p }
	sender.WithParent(receiver)

	// arrives after bind but before start: buffered by the sender and cached
	receiver.Input(avcFrame("P2", 97200))

	sender.Start()
	receiver.Input(avcFrame("P3", 100800))

	out := collect(t, recv, 4)
	// every packet exactly once, in order: cache first, then live
	require.Equal(t, []string{"K", "P1", "P2", "P3"}, payloads(out))
	for i := 1; i < len(out); i++ {
		require.Less(t, out[i-1].Timestamp, out[i].Timestamp)
	}
	require.Equal(t, uint32(97200), out[2].Timestamp, "last cached frame keeps its timestamp")
	require.Equal(t, uint32(100800), out[3].Timestamp, "live packets are untouched")

	require.Equal(t, 4, sender.Packets)
	require.Equal(t, 0, sender.Drops)

	sender.Close()
	sender.Wait()
}

func TestSenderWithoutGOP(t *testing.T) {
	receiver := newVideoReceiver()
	receiver.SetupGOP()
	receiver.Input(avcFrame("K", 100))

	recv := make(chan *Packet, 16)
	sender := NewSender(nil, receiver.Codec)
	sender.UseGOP = false
	sender.Output = func(p *Packet) { recv <- p }
	sender.WithParent(receiver)

	receiver.Input(avcFrame("P1", 200))
	sender.Start()
	receiver.Input(avcFrame("P2", 300))

	// plain sender: what was buffered since bind, then live
	require.Equal(t, []string{"P1", "P2"}, payloads(collect(t, recv, 2)))

	sender.Close()
	sender.Wait()
}

func TestSenderCloseDuringReplay(t *testing.T) {
	receiver := newVideoReceiver()
	receiver.SetupGOP()
	for i := range 50 {
		p := avcFrame("P", uint32(i)*3600)
		if i == 0 {
			p.Payload[0] = 'K'
		}
		receiver.Input(p)
	}

	recv := make(chan *Packet, 1)
	sender := NewSender(nil, receiver.Codec)
	sender.Output = func(p *Packet) { recv <- p }
	sender.WithParent(receiver)
	sender.Start()

	<-recv
	sender.Close()
	go func() {
		for range recv { // drain whatever was still in flight
		}
	}()
	sender.Wait()
	close(recv)
}

// The API marshals receivers and senders while packets flow, so the counters
// must not be read off the producer's goroutine unguarded. Meaningful under
// -race; a plain run just exercises the paths.
func TestStatsAreConcurrencySafe(t *testing.T) {
	receiver := newVideoReceiver()
	sender := NewSender(nil, receiver.Codec)
	sender.Output = func(*Packet) {}
	sender.WithParent(receiver)
	sender.Start()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 2000 {
			receiver.Input(avcFrame("K", uint32(i)*3600))
		}
	}()

	for range 2000 {
		_, _ = receiver.Stats()
		_, _, _ = sender.Stats()
		if _, err := receiver.MarshalJSON(); err != nil {
			t.Fatal(err)
		}
		if _, err := sender.MarshalJSON(); err != nil {
			t.Fatal(err)
		}
	}

	<-done
	sender.Close()
	sender.Wait()

	bytes, packets := receiver.Stats()
	require.Positive(t, bytes)
	require.Equal(t, 2000, packets)
}

// A stream that sends one keyframe and then only P frames (intra refresh,
// keyframes on request only) must not fill the memory.
func TestGopCacheDropsAGopWithoutEnd(t *testing.T) {
	codec := &Codec{Name: CodecH264, ClockRate: 90000, PayloadType: PayloadTypeRAW}
	c := NewGopCache(codec)

	c.Input(avcFrame("K", 0))
	for i := 1; i <= gopMaxFrames+50; i++ {
		c.Input(avcFrame("p", uint32(i)*3000))
	}

	frames, pending := c.Snapshot()
	require.Nil(t, frames, "a viewer waits for the next keyframe instead of a replay without a start")
	require.Nil(t, pending)

	c.Input(avcFrame("K", 9_000_000))
	c.Input(avcFrame("p", 9_003_000))
	frames, _ = c.Snapshot()
	require.Equal(t, []string{"K", "p"}, payloads(frames))
}

func TestGopCacheDropsAGopThatIsTooLarge(t *testing.T) {
	codec := &Codec{Name: CodecH264, ClockRate: 90000, PayloadType: PayloadTypeRAW}
	c := NewGopCache(codec)

	big := make([]byte, 1<<20)
	big[0] = 'K'
	c.Input(&Packet{Payload: big})
	big = make([]byte, 1<<20)
	for i := 0; i < gopMaxBytes>>20; i++ {
		c.Input(&Packet{Header: rtp.Header{Timestamp: uint32(i+1) * 3000}, Payload: big})
	}

	frames, _ := c.Snapshot()
	require.Nil(t, frames)
	require.LessOrEqual(t, cap(c.frames.data), 1<<20)
}

// A camera that never sets the marker bit never completes a frame.
func TestGopCacheDropsFragmentsOfAFrameWithoutEnd(t *testing.T) {
	codec := &Codec{Name: CodecH264, ClockRate: 90000, PayloadType: 96}
	c := NewGopCache(codec)

	fragment := string(make([]byte, 1400))
	for i := 0; i < 2*gopMaxBytes/1400; i++ {
		c.Input(rtpFragment(fragment, 3000, uint16(i), false))
	}

	require.Less(t, len(c.pending.data), gopMaxBytes)
	require.Less(t, cap(c.pending.data), 2*gopMaxBytes)
}

// A long GOP stays: a minute of a 25 fps camera.
func TestGopCacheKeepsALongGop(t *testing.T) {
	codec := &Codec{Name: CodecH264, ClockRate: 90000, PayloadType: PayloadTypeRAW}
	c := NewGopCache(codec)

	c.Input(avcFrame("K", 0))
	for i := 1; i < 1500; i++ {
		c.Input(avcFrame("p", uint32(i)*3600))
	}

	frames, _ := c.Snapshot()
	require.Len(t, frames, 1500)
}
