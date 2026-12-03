package rtmp

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

// peer writes RTMP messages the way the other side does, in chunks of its
// chunk size
type peer struct {
	buf  bytes.Buffer
	conn *Conn
}

func newPeer() *peer {
	p := &peer{}
	p.conn = &Conn{wr: &p.buf, wrPacketSize: 128}
	return p
}

func (p *peer) write(tagType byte, payload []byte) *peer {
	if err := p.conn.writeMessage(4, tagType, 0, payload); err != nil {
		panic(err)
	}
	return p
}

// setChunkSize is sent in chunks of the old size, the size is for the chunks
// after it
func (p *peer) setChunkSize(size uint32) *peer {
	p.write(TypeSetPacketSize, binary.BigEndian.AppendUint32(nil, size))
	p.conn.wrPacketSize = size
	return p
}

func (p *peer) reader() *Conn {
	// the server sets a deadline on the connection while it reads the commands
	conn, _ := net.Pipe()
	return &Conn{conn: conn, rd: &p.buf, wr: io.Discard, chunks: map[uint8]*chunk{}, rdPacketSize: 128}
}

func payload(size int, seed byte) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = seed + byte(i)
	}
	return b
}

// readVideo reads the messages up to the next video message
func readVideo(t *testing.T, c *Conn) []byte {
	t.Helper()
	for {
		msgType, _, b, err := c.readMessage()
		require.NoError(t, err)
		if msgType == TypeVideo {
			return b
		}
	}
}

// The peer can change the size of its chunks at any time. Applied only while
// the commands were read, a change while streaming cut the next frames at the
// old size: the chunk headers ended up in the frames, and from there on the
// stream was garbage.
func TestReadMessageAppliesTheChunkSizeWhileStreaming(t *testing.T) {
	frame1, frame2, frame3, frame4 := payload(300, 1), payload(10000, 2), payload(1000, 3), payload(50, 4)

	p := newPeer()
	p.write(TypeVideo, frame1)
	p.setChunkSize(4096).write(TypeVideo, frame2)
	// the change itself in more than one chunk
	p.setChunkSize(2).setChunkSize(300).write(TypeVideo, frame3)
	p.setChunkSize(1).write(TypeVideo, frame4)

	c := p.reader()
	require.Equal(t, frame1, readVideo(t, c))
	require.Equal(t, frame2, readVideo(t, c))
	require.Equal(t, frame3, readVideo(t, c))
	require.Equal(t, frame4, readVideo(t, c))
	require.Equal(t, uint32(1), c.rdPacketSize)

	_, _, _, err := c.readMessage()
	require.ErrorIs(t, err, io.EOF)
}

// The same while the FLV of a play or a publish is read.
func TestReadAppliesTheChunkSize(t *testing.T) {
	frame := payload(5000, 5)

	p := newPeer()
	p.setChunkSize(4096).write(TypeVideo, frame)

	c := p.reader()
	b := make([]byte, 4+11+4+4+11+len(frame))
	var n int
	for n < len(b) {
		m, err := c.Read(b[n:])
		require.NoError(t, err)
		n += m
	}
	// the change is passed on, the FLV demuxer skips it
	require.Equal(t, byte(TypeSetPacketSize), b[4])
	require.Equal(t, uint32(4), Uint24(b[5:]))
	b = b[4+11+4:]

	require.Equal(t, byte(TypeVideo), b[4])
	require.Equal(t, uint32(len(frame)), Uint24(b[5:]))
	require.Equal(t, frame, b[4+11:])
}

// A chunk size that is not four bytes, or a chunk size of 0, is no size the
// next chunks can be read with. The short one panicked while the commands were
// read: a single message of any client took the whole process down. With 0
// the next message read the rest of the connection one byte at a time.
func TestWrongChunkSize(t *testing.T) {
	for name, size := range map[string][]byte{
		"short": {0, 0, 16},
		"long":  {0, 0, 2, 0, 0xFF},
		"zero":  {0, 0, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			stream := func() *Conn {
				p := newPeer()
				p.write(TypeSetPacketSize, size).write(TypeVideo, payload(1000, 6))
				return p.reader()
			}

			// the server, while it reads the commands
			c := stream()
			require.NotPanics(t, func() {
				require.Equal(t, errInvalidChunkSize, c.ReadCommands())
			})

			// the client, while it waits for the response
			c = stream()
			require.NotPanics(t, func() {
				_, err := c.readResponse(func([]any) bool { return true })
				require.Equal(t, errInvalidChunkSize, err)
			})

			// both, while streaming
			c = stream()
			_, err := c.Read(make([]byte, 64*1024))
			require.Equal(t, errInvalidChunkSize, err)
			require.Equal(t, uint32(128), c.rdPacketSize)
		})
	}
}

// An empty chunk size changes nothing, the stream goes on.
func TestEmptyChunkSize(t *testing.T) {
	frame := payload(1000, 7)

	p := newPeer()
	p.write(TypeSetPacketSize, nil).write(TypeVideo, frame)

	c := p.reader()
	require.Equal(t, frame, readVideo(t, c))
	require.Equal(t, uint32(128), c.rdPacketSize)
}

func FuzzReadMessage(f *testing.F) {
	p := newPeer()
	p.write(TypeVideo, payload(300, 1)).setChunkSize(4096).write(TypeAudio, payload(5000, 2))
	f.Add(p.buf.Bytes())
	f.Add([]byte{0x02, 0, 0, 0, 0, 0, 2, TypeSetPacketSize, 0, 0, 0, 0, 0, 1})

	f.Fuzz(func(t *testing.T, b []byte) {
		c := &Conn{rd: bytes.NewReader(b), wr: io.Discard, chunks: map[uint8]*chunk{}, rdPacketSize: 128}
		for {
			if _, _, _, err := c.readMessage(); err != nil {
				return
			}
		}
	})
}

func TestSetChunkSizeInvalid(t *testing.T) {
	for _, tt := range []struct {
		name    string
		payload []byte
	}{
		{"short", []byte{0, 0, 1}},
		{"long", []byte{0, 0, 0, 128, 0}},
		{"zero", binary.BigEndian.AppendUint32(nil, 0)},
		{"reserved bit", binary.BigEndian.AppendUint32(nil, 0x80000000)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, reader := range []struct {
				name string
				read func(*Conn) error
			}{
				{"message", func(c *Conn) error { _, _, _, err := c.readMessage(); return err }},
				{"commands", (*Conn).ReadCommands},
				{"response", func(c *Conn) error { _, err := c.readResponse(func([]any) bool { return false }); return err }},
				{"play", (*Conn).writePlay},
				{"publish", (*Conn).writePublish},
			} {
				t.Run(reader.name, func(t *testing.T) {
					var buf bytes.Buffer
					w := &Conn{wr: &buf, wrPacketSize: 128}
					if err := w.writeMessage(2, TypeSetPacketSize, 0, tt.payload); err != nil {
						t.Fatal(err)
					}

					// the server sets a deadline on the connection while it reads the commands
					conn, _ := net.Pipe()
					c := &Conn{
						conn:         conn,
						rd:           &buf,
						wr:           io.Discard,
						rdPacketSize: 128,
						wrPacketSize: 128,
						chunks:       make(map[byte]*chunk),
					}

					if err := reader.read(c); err != errInvalidChunkSize {
						t.Fatalf("got %v, want %v", err, errInvalidChunkSize)
					}
					if c.rdPacketSize != 128 {
						t.Fatalf("chunk size changed to %d", c.rdPacketSize)
					}
				})
			}
		})
	}
}

func TestSetChunkSizeValid(t *testing.T) {
	for _, oldSize := range []uint32{1, 2, 3, 4, 128} {
		for _, newSize := range []uint32{1, 2, 3, 4, 128, 4096, 0x7FFFFFFF} {
			t.Run(fmt.Sprintf("%d_to_%d", oldSize, newSize), func(t *testing.T) {
				var buf bytes.Buffer
				w := &Conn{wr: &buf, wrPacketSize: oldSize}

				control := binary.BigEndian.AppendUint32(nil, newSize)
				if err := w.writeMessage(2, TypeSetPacketSize, 0, control); err != nil {
					t.Fatal(err)
				}

				w.wrPacketSize = newSize
				payload := bytes.Repeat([]byte{1, 2, 3}, 100)
				if err := w.writeMessage(3, TypeVideo, 42, payload); err != nil {
					t.Fatal(err)
				}

				c := &Conn{
					rd:           &buf,
					rdPacketSize: oldSize,
					chunks:       make(map[byte]*chunk),
				}

				typ, _, data, err := c.readMessage()
				if err != nil || typ != TypeSetPacketSize || !bytes.Equal(data, control) || c.rdPacketSize != newSize {
					t.Fatalf("control: type=%d data=%x size=%d err=%v", typ, data, c.rdPacketSize, err)
				}

				typ, ts, data, err := c.readMessage()
				if err != nil || typ != TypeVideo || ts != 42 || !bytes.Equal(data, payload) || buf.Len() != 0 {
					t.Fatalf("video: type=%d timestamp=%d size=%d remaining=%d err=%v", typ, ts, len(data), buf.Len(), err)
				}
			})
		}
	}
}

func TestSetChunkSizeEmpty(t *testing.T) {
	var buf bytes.Buffer
	w := &Conn{wr: &buf, wrPacketSize: 128}
	if err := w.writeMessage(2, TypeSetPacketSize, 0, nil); err != nil {
		t.Fatal(err)
	}

	c := &Conn{
		rd:           &buf,
		rdPacketSize: 128,
		chunks:       make(map[byte]*chunk),
	}

	typ, _, data, err := c.readMessage()
	if err != nil || typ != TypeSetPacketSize || len(data) != 0 {
		t.Fatalf("type=%d data=%x err=%v", typ, data, err)
	}
	if c.rdPacketSize != 128 {
		t.Fatalf("chunk size changed to %d", c.rdPacketSize)
	}
}

func TestSetChunkSizeTruncated(t *testing.T) {
	var buf bytes.Buffer
	w := &Conn{wr: &buf, wrPacketSize: 128}
	if err := w.writeMessage(2, TypeSetPacketSize, 0, binary.BigEndian.AppendUint32(nil, 4096)); err != nil {
		t.Fatal(err)
	}
	buf.Truncate(buf.Len() - 1)

	c := &Conn{
		rd:           &buf,
		rdPacketSize: 128,
		chunks:       make(map[byte]*chunk),
	}

	if _, _, _, err := c.readMessage(); err != io.ErrUnexpectedEOF {
		t.Fatalf("got %v, want %v", err, io.ErrUnexpectedEOF)
	}
	if c.rdPacketSize != 128 {
		t.Fatalf("chunk size changed to %d", c.rdPacketSize)
	}
}
