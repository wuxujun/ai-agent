package askpipeline

import (
	"strings"
	"time"
	"unicode/utf8"
)

const (
	deltaFlushRunes    = 48
	deltaFlushInterval = 100 * time.Millisecond
)

// deltaBuffer coalesces small answer chunks so a stream emits roughly one
// event per ~48 characters or per 100ms instead of one per model token.
type deltaBuffer struct {
	emit      func(string)
	pending   strings.Builder
	all       strings.Builder
	lastFlush time.Time
	now       func() time.Time
}

func newDeltaBuffer(emit func(string)) *deltaBuffer {
	return &deltaBuffer{emit: emit, now: time.Now, lastFlush: time.Now()}
}

func (b *deltaBuffer) add(text string) {
	if text == "" {
		return
	}
	b.pending.WriteString(text)
	b.all.WriteString(text)
	if utf8.RuneCountInString(b.pending.String()) >= deltaFlushRunes || b.now().Sub(b.lastFlush) >= deltaFlushInterval {
		b.flush()
	}
}

func (b *deltaBuffer) flush() {
	if b.pending.Len() == 0 {
		return
	}
	b.emit(b.pending.String())
	b.pending.Reset()
	b.lastFlush = b.now()
}

func (b *deltaBuffer) total() string { return b.all.String() }
