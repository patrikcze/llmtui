package clipboard

import (
	"io"
	"strings"
	"testing"
)

func TestCappedBufferBoundsEveryCopy(t *testing.T) {
	const limit = 1000
	for _, size := range []int{limit - 1, limit, limit + 1, 5_000_000} {
		text := strings.Repeat("x", size)
		for name, src := range map[string]io.Reader{
			"with a fast path":    strings.NewReader(text),
			"without a fast path": struct{ io.Reader }{strings.NewReader(text)},
		} {
			b := &cappedBuffer{limit: limit}
			n, err := io.Copy(b, src)
			if err != nil || n != int64(size) || b.Len() != min(size, limit) {
				t.Errorf("%s, %d bytes: copied %d, kept %d, err %v", name, size, n, b.Len(), err)
			}
		}
	}
}
