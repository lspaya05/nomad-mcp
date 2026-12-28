package runner

import (
	"bytes"
	"sync"
)

// bounded keeps the first and last bytes of what is written to it.
type bounded struct {
	mu      sync.Mutex
	headMax int
	tailMax int
	head    []byte
	tail    []byte // trimmed once it reaches twice tailMax
	dropped bool
}

const cutMarker = "\n... output cut ...\n"

// newBounded keeps at most max bytes, marker included.
func newBounded(max int) *bounded {
	max -= len(cutMarker)
	return &bounded{headMax: max / 4, tailMax: max - max/4}
}

func (b *bounded) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if room := b.headMax - len(b.head); room > 0 {
		room = min(room, len(p))
		b.head = append(b.head, p[:room]...)
		p = p[room:]
	}
	b.tail = append(b.tail, p...)
	if len(b.tail) >= 2*b.tailMax {
		b.tail = append(b.tail[:0], b.tail[len(b.tail)-b.tailMax:]...)
		b.dropped = true
	}
	return n, nil
}

func (b *bounded) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	tail, cut := b.tail, b.dropped
	if len(tail) > b.tailMax {
		tail, cut = tail[len(tail)-b.tailMax:], true
	}
	var out bytes.Buffer
	out.Write(b.head)
	if cut {
		out.WriteString(cutMarker)
	}
	out.Write(tail)
	return out.Bytes()
}

// maxLine bounds one buffered line. A longer line is handed over in pieces.
const maxLine = 1 << 20

// lines splits a stream into lines. It is used by one goroutine at a time.
type lines struct {
	buf  []byte
	emit func(line []byte) // with its newline, unless cut or last
}

func (l *lines) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		end := i + 1
		if i < 0 {
			end = len(p)
		}
		end = min(end, maxLine-len(l.buf))
		l.buf = append(l.buf, p[:end]...)
		p = p[end:]
		if l.buf[len(l.buf)-1] == '\n' || len(l.buf) == maxLine {
			l.flush()
		}
	}
	return n, nil
}

func (l *lines) flush() {
	if len(l.buf) > 0 {
		l.emit(l.buf)
		l.buf = l.buf[:0]
	}
}
