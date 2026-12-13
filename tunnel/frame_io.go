package tunnel

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
)

const (
	// MaxFrameBytes bounds the maximum JSON-line control frame size.
	MaxFrameBytes = 64 * 1024

	frameReaderBufferSize = 4096
)

var (
	ErrFrameTooLarge = errors.New("frame too large")

	frameReaderPool = sync.Pool{
		New: func() any {
			return bufio.NewReaderSize(nil, frameReaderBufferSize)
		},
	}
)

// ReadFrame reads a single newline-delimited JSON Frame using buffered I/O.
// Callers that may receive pipelined payload bytes immediately after the frame
// on the same connection should use ReadFrameAndWrap instead.
func ReadFrame(r io.Reader) (Frame, error) {
	if br, ok := r.(*bufio.Reader); ok {
		return decodeFrameFromBufio(br)
	}
	br := frameReaderPool.Get().(*bufio.Reader)
	br.Reset(r)
	frame, err := decodeFrameFromBufio(br)
	br.Reset(nil)
	frameReaderPool.Put(br)
	return frame, err
}

// ReadFrameAndWrap reads one newline-delimited JSON Frame from conn using a
// pooled bufio.Reader instead of 1-byte syscalls. If no extra bytes were read
// ahead past the newline (the common request-response case), the bufio.Reader
// is immediately returned to the pool and conn is returned unwrapped. If extra
// pipelined bytes were buffered, a BufferedStream wrapper is returned that
// drains those bytes first and then releases the pooled reader automatically.
func ReadFrameAndWrap(conn io.ReadWriteCloser) (Frame, io.ReadWriteCloser, error) {
	if bs, ok := conn.(*BufferedStream); ok {
		if frame, err, handled := bs.readFrameIfBuffered(); handled {
			if err != nil {
				return Frame{}, nil, err
			}
			return frame, bs.unwrapIfDrained(), nil
		}
		conn = bs.ReadWriteCloser
	}

	br := frameReaderPool.Get().(*bufio.Reader)
	br.Reset(conn)
	frame, err := decodeFrameFromBufio(br)
	if err != nil {
		br.Reset(nil)
		frameReaderPool.Put(br)
		return Frame{}, nil, err
	}
	if br.Buffered() == 0 {
		br.Reset(nil)
		frameReaderPool.Put(br)
		return frame, conn, nil
	}
	return frame, &BufferedStream{ReadWriteCloser: conn, br: br}, nil
}

// WriteFrame encodes and writes a single JSON-line Frame.
func WriteFrame(w io.Writer, frame Frame) error {
	data, err := EncodeFrame(frame)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func decodeFrameFromBufio(br *bufio.Reader) (Frame, error) {
	line, err := readLineBounded(br, MaxFrameBytes)
	if err != nil {
		return Frame{}, err
	}
	var frame Frame
	if err := json.Unmarshal(line, &frame); err != nil {
		return Frame{}, err
	}
	return frame, nil
}

func readLineBounded(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var line []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			if len(line)+len(frag) > maxBytes {
				return nil, ErrFrameTooLarge
			}
			line = append(line, frag...)
		}
		if err == nil {
			return line, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return nil, err
	}
}

// BufferedStream wraps an io.ReadWriteCloser that still has buffered unread
// bytes from a pooled bufio.Reader. Once drained, the reader is returned to
// frameReaderPool and subsequent Reads bypass directly to the underlying conn.
type BufferedStream struct {
	io.ReadWriteCloser
	mu sync.Mutex
	br *bufio.Reader
}

func (s *BufferedStream) readFrameIfBuffered() (Frame, error, bool) {
	s.mu.Lock()
	br := s.br
	s.mu.Unlock()
	if br == nil {
		return Frame{}, nil, false
	}
	frame, err := decodeFrameFromBufio(br)
	return frame, err, true
}

func (s *BufferedStream) unwrapIfDrained() io.ReadWriteCloser {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.br != nil && s.br.Buffered() == 0 {
		s.br.Reset(nil)
		frameReaderPool.Put(s.br)
		s.br = nil
		return s.ReadWriteCloser
	}
	if s.br == nil {
		return s.ReadWriteCloser
	}
	return s
}

func (s *BufferedStream) Read(p []byte) (int, error) {
	s.mu.Lock()
	br := s.br
	if br == nil {
		s.mu.Unlock()
		return s.ReadWriteCloser.Read(p)
	}
	n, err := br.Read(p)
	if br.Buffered() == 0 {
		br.Reset(nil)
		frameReaderPool.Put(br)
		s.br = nil
	}
	s.mu.Unlock()
	return n, err
}

func (s *BufferedStream) Close() error {
	s.mu.Lock()
	if s.br != nil {
		s.br.Reset(nil)
		frameReaderPool.Put(s.br)
		s.br = nil
	}
	s.mu.Unlock()
	return s.ReadWriteCloser.Close()
}

func (s *BufferedStream) CloseWrite() error {
	if closer, ok := s.ReadWriteCloser.(interface{ CloseWrite() error }); ok {
		return closer.CloseWrite()
	}
	return s.Close()
}

func (s *BufferedStream) CloseRead() error {
	if closer, ok := s.ReadWriteCloser.(interface{ CloseRead() error }); ok {
		return closer.CloseRead()
	}
	return nil
}

func (s *BufferedStream) CancelRead(code quic.StreamErrorCode) {
	if closer, ok := s.ReadWriteCloser.(interface{ CancelRead(quic.StreamErrorCode) }); ok {
		closer.CancelRead(code)
	}
}

func (s *BufferedStream) SetDeadline(t time.Time) error {
	if d, ok := s.ReadWriteCloser.(interface{ SetDeadline(time.Time) error }); ok {
		return d.SetDeadline(t)
	}
	return nil
}

func (s *BufferedStream) SetReadDeadline(t time.Time) error {
	if d, ok := s.ReadWriteCloser.(interface{ SetReadDeadline(time.Time) error }); ok {
		return d.SetReadDeadline(t)
	}
	return nil
}

func (s *BufferedStream) SetWriteDeadline(t time.Time) error {
	if d, ok := s.ReadWriteCloser.(interface{ SetWriteDeadline(time.Time) error }); ok {
		return d.SetWriteDeadline(t)
	}
	return nil
}
