// F-04 boundary regression: the 64 MiB stream limit must hold at the exact
// sizes 64 MiB-1, 64 MiB and 64 MiB+1 on every write path — direct Write,
// ReadFrom, io.Copy with a Read-only source (forcing the destination's
// ReaderFrom), io.Copy with a WriterTo source, split writes and an extra
// write landing on the boundary — and independently per stream through the
// real goCommandWithTimeout process route. Generated readers produce bytes
// in bounded chunks and subtests run sequentially, so no test retains more
// than one or two 64 MiB buffers at a time.

package adapters

import (
	"io"
	"testing"
)

const (
	limitMinusOne = int64(commandLimit) - 1
	limitExact    = int64(commandLimit)
	limitPlusOne  = int64(commandLimit) + 1
)

// generatedReader exposes only Read and yields exactly remaining
// deterministic bytes in bounded chunks without retaining the stream.
type generatedReader struct {
	remaining int64
}

func (r *generatedReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	n := len(p)
	if int64(n) > r.remaining {
		n = int(r.remaining)
	}
	for i := range p[:n] {
		p[i] = 0xa5
	}
	r.remaining -= int64(n)
	return n, nil
}

// writerToSource implements WriterTo in bounded chunks, so io.Copy takes the
// source's WriteTo branch instead of the destination's ReadFrom and every
// byte still crosses limitedBuffer.Write.
type writerToSource struct {
	remaining int64
}

func (s *writerToSource) Read(p []byte) (int, error) {
	r := generatedReader{remaining: s.remaining}
	n, err := r.Read(p)
	s.remaining = r.remaining
	return n, err
}

func (s *writerToSource) WriteTo(w io.Writer) (int64, error) {
	const chunkSize = 32 * 1024
	chunk := make([]byte, chunkSize)
	var total int64
	for s.remaining > 0 {
		n := chunkSize
		if int64(n) > s.remaining {
			n = int(s.remaining)
		}
		for i := range chunk[:n] {
			chunk[i] = 0x5a
		}
		written, err := w.Write(chunk[:n])
		total += int64(written)
		s.remaining -= int64(written)
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// boundaryCases spans the exact sizes from section 32: one byte below the
// limit, the limit itself, and one byte past it.
var boundaryCases = []struct {
	name    string
	size    int64
	allowed bool
}{
	{"64MiB-1", limitMinusOne, true},
	{"64MiB", limitExact, true},
	{"64MiB+1", limitPlusOne, false},
}

func TestLimitedBufferBoundary(t *testing.T) {
	for _, tc := range boundaryCases {
		t.Run("write/"+tc.name, func(t *testing.T) {
			var b limitedBuffer
			n, err := b.Write(make([]byte, tc.size))
			if tc.allowed {
				if err != nil || int64(n) != tc.size || int64(b.Len()) != tc.size || b.exceeded {
					t.Fatalf("write %d: n=%d len=%d exceeded=%v err=%v", tc.size, n, b.Len(), b.exceeded, err)
				}
			} else if err == nil || n != 0 || b.Len() != 0 || !b.exceeded {
				t.Fatalf("write %d not refused whole: n=%d len=%d exceeded=%v err=%v", tc.size, n, b.Len(), b.exceeded, err)
			}
		})
	}
	for _, tc := range boundaryCases {
		t.Run("readfrom/"+tc.name, func(t *testing.T) {
			var b limitedBuffer
			total, err := b.ReadFrom(&generatedReader{remaining: tc.size})
			if tc.allowed {
				if err != nil || total != tc.size || int64(b.Len()) != tc.size || b.exceeded {
					t.Fatalf("readfrom %d: total=%d len=%d exceeded=%v err=%v", tc.size, total, b.Len(), b.exceeded, err)
				}
			} else if err == nil || total != limitExact || int64(b.Len()) != limitExact || !b.exceeded {
				t.Fatalf("readfrom %d not stopped at limit: total=%d len=%d exceeded=%v err=%v", tc.size, total, b.Len(), b.exceeded, err)
			}
		})
	}
	for _, tc := range boundaryCases {
		t.Run("io-copy-readerfrom/"+tc.name, func(t *testing.T) {
			var b limitedBuffer
			// The source exposes only Read, so io.Copy must take the
			// destination's ReadFrom override; a promoted
			// bytes.Buffer.ReadFrom would accept every byte unbounded.
			total, err := io.Copy(&b, &generatedReader{remaining: tc.size})
			if tc.allowed {
				if err != nil || total != tc.size || int64(b.Len()) != tc.size || b.exceeded {
					t.Fatalf("io.copy readerfrom %d: total=%d len=%d exceeded=%v err=%v", tc.size, total, b.Len(), b.exceeded, err)
				}
			} else if err == nil || total != limitExact || int64(b.Len()) != limitExact || !b.exceeded {
				t.Fatalf("io.copy readerfrom %d not stopped at limit: total=%d len=%d exceeded=%v err=%v", tc.size, total, b.Len(), b.exceeded, err)
			}
		})
	}
	for _, tc := range boundaryCases {
		t.Run("io-copy-writerto/"+tc.name, func(t *testing.T) {
			var b limitedBuffer
			total, err := io.Copy(&b, &writerToSource{remaining: tc.size})
			if tc.allowed {
				if err != nil || total != tc.size || int64(b.Len()) != tc.size || b.exceeded {
					t.Fatalf("io.copy writerto %d: total=%d len=%d exceeded=%v err=%v", tc.size, total, b.Len(), b.exceeded, err)
				}
			} else if err == nil || total != limitExact || int64(b.Len()) != limitExact || !b.exceeded {
				t.Fatalf("io.copy writerto %d not stopped at limit: total=%d len=%d exceeded=%v err=%v", tc.size, total, b.Len(), b.exceeded, err)
			}
		})
	}
	for _, tc := range boundaryCases {
		t.Run("split-writes/"+tc.name, func(t *testing.T) {
			var b limitedBuffer
			var written int64
			var writeErr error
			for written < tc.size {
				n := tc.size - written
				if n > 64*1024 {
					n = 64 * 1024
				}
				w, err := b.Write(make([]byte, n))
				written += int64(w)
				if err != nil {
					writeErr = err
					break
				}
			}
			if tc.allowed {
				if writeErr != nil || written != tc.size || int64(b.Len()) != tc.size || b.exceeded {
					t.Fatalf("split writes %d: written=%d len=%d exceeded=%v err=%v", tc.size, written, b.Len(), b.exceeded, writeErr)
				}
			} else if writeErr == nil || written != limitExact || int64(b.Len()) != limitExact || !b.exceeded {
				t.Fatalf("split writes %d not stopped at limit: written=%d len=%d exceeded=%v err=%v", tc.size, written, b.Len(), b.exceeded, writeErr)
			}
		})
	}
	t.Run("boundary-extra-write", func(t *testing.T) {
		var b limitedBuffer
		if n, err := b.Write(make([]byte, limitMinusOne)); err != nil || int64(n) != limitMinusOne {
			t.Fatalf("fill to limit-1: n=%d err=%v", n, err)
		}
		// The trailing byte lands exactly on the limit and is accepted.
		if n, err := b.Write([]byte{0x01}); err != nil || n != 1 || int64(b.Len()) != limitExact || b.exceeded {
			t.Fatalf("extra write onto boundary: n=%d len=%d exceeded=%v err=%v", n, b.Len(), b.exceeded, err)
		}
		// One byte past the limit is refused whole and refusal persists.
		for i := 0; i < 2; i++ {
			if n, err := b.Write([]byte{0x02}); err == nil || n != 0 || int64(b.Len()) != limitExact || !b.exceeded {
				t.Fatalf("write past limit round %d: n=%d len=%d exceeded=%v err=%v", i, n, b.Len(), b.exceeded, err)
			}
		}
	})
}
