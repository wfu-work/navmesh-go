package tunnel

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

type countingReadWriteCloser struct {
	reader *bytes.Reader
	reads  int
}

func (c *countingReadWriteCloser) Read(p []byte) (int, error) {
	c.reads++
	return c.reader.Read(p)
}

func (c *countingReadWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (c *countingReadWriteCloser) Close() error                { return nil }

func TestReadFrameAndWrapPreservesPipelinedPayloadAndMinimizesReads(t *testing.T) {
	frameBytes, err := EncodeFrame(Frame{
		Type:       FrameTypeOpenTCP,
		RequestID:  "req-1234567890",
		TargetHost: "127.0.0.1",
		TargetPort: 8080,
	})
	if err != nil {
		t.Fatalf("EncodeFrame: %v", err)
	}
	pipelined := append(append([]byte{}, frameBytes...), []byte("GET / HTTP/1.1\r\nHost: test\r\n\r\n")...)

	conn := &countingReadWriteCloser{reader: bytes.NewReader(pipelined)}
	frame, wrapped, err := ReadFrameAndWrap(conn)
	if err != nil {
		t.Fatalf("ReadFrameAndWrap: %v", err)
	}
	if frame.Type != FrameTypeOpenTCP || frame.TargetPort != 8080 {
		t.Fatalf("unexpected frame: %+v", frame)
	}
	if conn.reads > 2 {
		t.Fatalf("expected buffered read to take <=2 Read calls, got %d", conn.reads)
	}
	rest, err := io.ReadAll(wrapped)
	if err != nil {
		t.Fatalf("ReadAll wrapped: %v", err)
	}
	if string(rest) != "GET / HTTP/1.1\r\nHost: test\r\n\r\n" {
		t.Fatalf("pipelined bytes corrupted: %q", string(rest))
	}
	_ = wrapped.Close()

	// When no pipelined bytes exist, conn is returned unwrapped directly.
	plainConn := &countingReadWriteCloser{reader: bytes.NewReader(frameBytes)}
	_, unwrapped, err := ReadFrameAndWrap(plainConn)
	if err != nil {
		t.Fatalf("ReadFrameAndWrap exact: %v", err)
	}
	if unwrapped != plainConn {
		t.Fatalf("expected unwrapped original conn when no trailing bytes buffered")
	}

	// Oversized frames are rejected cleanly.
	huge := &countingReadWriteCloser{reader: bytes.NewReader([]byte(strings.Repeat("a", MaxFrameBytes+10) + "\n"))}
	if _, _, err := ReadFrameAndWrap(huge); err != ErrFrameTooLarge {
		t.Fatalf("expected ErrFrameTooLarge, got %v", err)
	}
}

func BenchmarkReadFrameAndWrap(b *testing.B) {
	frameBytes, _ := EncodeFrame(Frame{
		Type:       FrameTypeOpenTCP,
		RequestID:  "req-benchmark-0001",
		TargetHost: "127.0.0.1",
		TargetPort: 7090,
	})
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		conn := &countingReadWriteCloser{reader: bytes.NewReader(frameBytes)}
		if _, _, err := ReadFrameAndWrap(conn); err != nil {
			b.Fatal(err)
		}
	}
}
