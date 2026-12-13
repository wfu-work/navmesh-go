package streambridge

import (
	"bytes"
	"io"
	"testing"
	"time"
)

type deadlineTrackingConn struct {
	reader             *bytes.Reader
	buf                bytes.Buffer
	readDeadlineCalls  int
	writeDeadlineCalls int
}

func (c *deadlineTrackingConn) Read(p []byte) (int, error)         { return c.reader.Read(p) }
func (c *deadlineTrackingConn) Write(p []byte) (int, error)        { return c.buf.Write(p) }
func (c *deadlineTrackingConn) Close() error                       { return nil }
func (c *deadlineTrackingConn) SetReadDeadline(time.Time) error    { c.readDeadlineCalls++; return nil }
func (c *deadlineTrackingConn) SetWriteDeadline(time.Time) error   { c.writeDeadlineCalls++; return nil }

func TestCopyWithIdleDeadlineThrottlesDeadlineUpdates(t *testing.T) {
	// 2 MB payload = 64 chunks of 32 KB.
	payload := bytes.Repeat([]byte("navmesh-stream-payload-"), 90_000)
	src := &deadlineTrackingConn{reader: bytes.NewReader(payload)}
	dst := &deadlineTrackingConn{}

	n, err := CopyWithIdleDeadline(dst, src, 30*time.Second)
	if err != nil && err != io.EOF {
		t.Fatalf("CopyWithIdleDeadline: %v", err)
	}
	if n != int64(len(payload)) || !bytes.Equal(dst.buf.Bytes(), payload) {
		t.Fatalf("copied %d bytes, want %d", n, len(payload))
	}
	// With 2s throttling, a fast in-memory transfer should invoke Set*Deadline <= 2 times, not 64+.
	if src.readDeadlineCalls > 2 || dst.writeDeadlineCalls > 2 {
		t.Fatalf("expected throttled deadline calls (<=2), got read=%d write=%d", src.readDeadlineCalls, dst.writeDeadlineCalls)
	}
}

func BenchmarkCopyWithIdleDeadline(b *testing.B) {
	payload := bytes.Repeat([]byte("x"), 256*1024)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		src := &deadlineTrackingConn{reader: bytes.NewReader(payload)}
		dst := &deadlineTrackingConn{}
		if _, err := CopyWithIdleDeadline(dst, src, 30*time.Second); err != nil && err != io.EOF {
			b.Fatal(err)
		}
	}
}
