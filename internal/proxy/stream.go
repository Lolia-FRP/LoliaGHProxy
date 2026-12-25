package proxy

import (
	"context"
	"io"
	"net/http"
	"os"
	"sync"
)

// A single writer publishes a monotonically growing prefix. The final byte
// is not visible until commit/abort, so a completed download can immediately
// be reopened. Readers never share an OS file offset or block the writer.
type progress struct {
	file      *os.File
	size      int64
	mu        sync.Mutex
	available int64
	written   int64 // producer only
	finished  bool
	wake      chan struct{}
}

func (s *progress) publish(n int64, finished bool) {
	s.mu.Lock()
	s.available = n
	s.finished = finished
	if s.wake != nil {
		close(s.wake)
		s.wake = nil
	}
	s.mu.Unlock()
}

func (s *progress) Write(b []byte) (int, error) {
	if int64(len(b)) > s.size-s.written {
		return 0, io.ErrShortWrite
	}
	n, err := s.file.Write(b)
	s.written += int64(n)
	if s.written < s.size {
		s.publish(s.written, false)
	}
	return n, err
}

type liveReader struct {
	ctx    context.Context
	stream *progress
	pos    int64
}

func (r *liveReader) Read(b []byte) (int, error) {
	s := r.stream
	for {
		s.mu.Lock()
		left := s.available - r.pos
		if left > 0 {
			s.mu.Unlock()
			n, err := s.file.ReadAt(b[:min(int64(len(b)), left)], r.pos)
			r.pos += int64(n)
			return n, err
		}
		if s.finished {
			s.mu.Unlock()
			if r.pos < s.size {
				return 0, io.ErrUnexpectedEOF
			}
			return 0, io.EOF
		}
		if s.wake == nil {
			s.wake = make(chan struct{})
		}
		wake := s.wake
		s.mu.Unlock()
		select {
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		case <-wake:
		}
	}
}

func (r *liveReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += r.pos
	case io.SeekEnd:
		offset += r.stream.size
	default:
		return 0, os.ErrInvalid
	}
	if offset < 0 {
		return 0, os.ErrInvalid
	}
	r.pos = offset
	return offset, nil
}

type flushWriter struct{ http.ResponseWriter }

func (w flushWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if err == nil {
		err = http.NewResponseController(w.ResponseWriter).Flush()
	}
	return n, err
}
