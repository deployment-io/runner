package agenttools

import (
	"io"
	"sync"
)

// serializedWriter is a writer whose Write calls run one at a time under mu,
// which the writers it was made with share.
type serializedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s serializedWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// SerializedWriters wraps ws so that every Write call on any of them is whole
// and runs alone: writers that share an underlying writer (a log and a
// MultiWriter of it), or one that isn't safe for concurrent writes (a
// bytes.Buffer), can be written from several goroutines. Writes from different
// goroutines may interleave; a single Write never splits. A nil writer stays
// nil.
func SerializedWriters(ws ...io.Writer) []io.Writer {
	mu := &sync.Mutex{}
	out := make([]io.Writer, len(ws))
	for i, w := range ws {
		if w != nil {
			out[i] = serializedWriter{mu: mu, w: w}
		}
	}
	return out
}
