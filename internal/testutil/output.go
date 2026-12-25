package testutil

import "sync"

// ByteCapture records the bytes of each Write call. It is safe for renderers
// and delayed output callbacks to use concurrently.
type ByteCapture struct {
	mu     sync.Mutex
	writes [][]byte
}

// NewByteCapture creates an empty byte-level output capture.
func NewByteCapture() *ByteCapture {
	return &ByteCapture{}
}

// Write records p as one output write.
func (c *ByteCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.writes = append(c.writes, append([]byte(nil), p...))
	return len(p), nil
}

// Writes returns copies of the bytes passed to each Write call, in order.
func (c *ByteCapture) Writes() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()

	writes := make([][]byte, len(c.writes))
	for i, write := range c.writes {
		writes[i] = append([]byte(nil), write...)
	}
	return writes
}
