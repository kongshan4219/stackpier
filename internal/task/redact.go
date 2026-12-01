package task

import (
	"bytes"
	"sort"
	"strings"
	"sync"

	"github.com/kongshan4219/stackpier/internal/config"
)

const redactWriteChunkSize = 32 * 1024

var redactedPlaceholderBytes = []byte(RedactedPlaceholder)

// RedactString replaces all occurrences of any non-empty secret in s with
// RedactedPlaceholder using left-to-right longest-first matching so overlapping
// or prefix-nested secrets leave no plaintext suffix fragments.
func RedactString(s string, secrets ...string) string {
	if s == "" || len(secrets) == 0 {
		return s
	}
	sorted := normalizeSecrets(secrets)
	if len(sorted) == 0 {
		return s
	}

	var firstByte [256]bool
	for _, sec := range sorted {
		firstByte[sec[0]] = true
	}

	var b strings.Builder
	b.Grow(len(s))

	raw := []byte(s)
	n := len(raw)
	i := 0
	for i < n {
		if !firstByte[raw[i]] {
			start := i
			i++
			for i < n && !firstByte[raw[i]] {
				i++
			}
			b.Write(raw[start:i])
			continue
		}

		matched := false
		for _, sec := range sorted {
			if len(sec) <= n-i && bytes.HasPrefix(raw[i:], sec) {
				b.WriteString(RedactedPlaceholder)
				i += len(sec)
				matched = true
				break
			}
		}
		if !matched {
			b.WriteByte(raw[i])
			i++
		}
	}
	return b.String()
}

// OutputBuffer is a concurrency-safe io.Writer that performs exact cross-chunk
// streaming secret redaction before storing bytes in a bounded tail ring buffer
// of at most maxBytes bytes.
type OutputBuffer struct {
	mu        sync.Mutex
	maxBytes  int
	secretSet map[string]struct{}
	secrets   [][]byte
	firstByte [256]bool
	pending   []byte
	tail      tailRing
	version   uint64
}

// NewOutputBuffer constructs an OutputBuffer bounded to maxBytes (falling back to
// config.DefaultTaskOutputMaxBytes when maxBytes <= 0) with optional initial secrets.
func NewOutputBuffer(maxBytes int, secrets ...string) *OutputBuffer {
	if maxBytes <= 0 {
		maxBytes = config.DefaultTaskOutputMaxBytes
	}
	b := &OutputBuffer{
		maxBytes:  maxBytes,
		secretSet: make(map[string]struct{}),
		tail:      newTailRing(maxBytes),
	}
	if len(secrets) > 0 {
		b.AddSecrets(secrets...)
	}
	return b
}

// AddSecrets registers additional sensitive values. Existing buffered tail output is
// immediately scrubbed as well so late-registered secrets cannot remain in memory.
func (b *OutputBuffer) AddSecrets(secrets ...string) {
	if b == nil || len(secrets) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	added := false
	for _, s := range secrets {
		if s == "" {
			continue
		}
		if _, exists := b.secretSet[s]; !exists {
			b.secretSet[s] = struct{}{}
			added = true
		}
	}
	if !added {
		return
	}

	b.rebuildSecretsLocked()

	// Retroactively scrub any bytes already committed to the tail buffer.
	if b.tail.size > 0 {
		wasTruncated := b.tail.truncated
		current := b.tail.rawString()
		scrubbed := redactWithSorted(current, b.secrets, &b.firstByte)
		if scrubbed != current {
			b.tail.reset([]byte(scrubbed))
			b.tail.truncated = b.tail.truncated || wasTruncated
			b.version++
		}
	}
	if len(b.pending) > 0 {
		b.processPendingLocked(false)
	}
}

// Secrets returns a snapshot copy of all registered non-empty secrets.
func (b *OutputBuffer) Secrets() []string {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	out := make([]string, len(b.secrets))
	for i, sec := range b.secrets {
		out[i] = string(sec)
	}
	return out
}

// Write redacts p across arbitrary chunk boundaries and appends the redacted stream
// to the bounded tail buffer. It always consumes all bytes of p and returns len(p), nil.
func (b *OutputBuffer) Write(p []byte) (int, error) {
	if b == nil || len(p) == 0 {
		return len(p), nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.secrets) == 0 {
		b.tail.write(p)
		b.version++
		return len(p), nil
	}

	for offset := 0; offset < len(p); offset += redactWriteChunkSize {
		end := offset + redactWriteChunkSize
		if end > len(p) {
			end = len(p)
		}
		b.pending = append(b.pending, p[offset:end]...)
		b.processPendingLocked(false)
	}
	return len(p), nil
}

// Flush commits all remaining pending bytes at end-of-stream, applying final
// longest-first redaction before writing to the bounded tail buffer.
func (b *OutputBuffer) Flush() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.pending) == 0 {
		return
	}
	b.processPendingLocked(true)
}

// Snapshot returns the currently committed redacted tail without flushing tentative
// secret prefixes held in pending. Guaranteed len(result) <= maxBytes.
func (b *OutputBuffer) Snapshot() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tail.utf8String()
}

// String returns the currently committed redacted tail (call Flush first at EOF).
func (b *OutputBuffer) String() string {
	return b.Snapshot()
}

// Version returns a monotonically increasing revision counter incremented whenever
// committed tail bytes change.
func (b *OutputBuffer) Version() uint64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.version
}

func (b *OutputBuffer) rebuildSecretsLocked() {
	list := make([]string, 0, len(b.secretSet))
	for s := range b.secretSet {
		list = append(list, s)
	}
	b.secrets = normalizeSecrets(list)
	b.firstByte = [256]bool{}
	for _, sec := range b.secrets {
		b.firstByte[sec[0]] = true
	}
}

func (b *OutputBuffer) processPendingLocked(eof bool) {
	if len(b.pending) == 0 {
		return
	}
	if len(b.secrets) == 0 {
		b.tail.write(b.pending)
		b.pending = b.pending[:0]
		b.version++
		return
	}

	pos := 0
	n := len(b.pending)
	wrote := false

	for pos < n {
		// Fast path: emit contiguous bytes that cannot begin any secret.
		if !b.firstByte[b.pending[pos]] {
			start := pos
			pos++
			for pos < n && !b.firstByte[b.pending[pos]] {
				pos++
			}
			b.tail.write(b.pending[start:pos])
			wrote = true
			continue
		}

		rem := b.pending[pos:]
		// If more chunks may arrive and rem is a strict prefix of any secret,
		// wait so a longer secret spanning chunks cannot be split or missed.
		if !eof && hasStrictPrefixSecret(rem, b.secrets) {
			break
		}

		// Commit longest matching secret at pos (secrets are ordered longest-first).
		matchedLen := 0
		for _, sec := range b.secrets {
			if len(sec) <= len(rem) && bytes.HasPrefix(rem, sec) {
				matchedLen = len(sec)
				break
			}
		}
		if matchedLen > 0 {
			b.tail.write(redactedPlaceholderBytes)
			pos += matchedLen
			wrote = true
		} else {
			b.tail.write(rem[:1])
			pos++
			wrote = true
		}
	}

	if pos > 0 {
		remaining := n - pos
		if remaining > 0 {
			copy(b.pending[:remaining], b.pending[pos:])
		}
		b.pending = b.pending[:remaining]
	}
	if wrote {
		b.version++
	}
}

func hasStrictPrefixSecret(rem []byte, secrets [][]byte) bool {
	remLen := len(rem)
	for _, sec := range secrets {
		// secrets is sorted by descending length; once len(sec) <= remLen,
		// no subsequent secret can be strictly longer than rem.
		if len(sec) <= remLen {
			return false
		}
		if bytes.HasPrefix(sec, rem) {
			return true
		}
	}
	return false
}

func normalizeSecrets(secrets []string) [][]byte {
	seen := make(map[string]struct{}, len(secrets))
	unique := make([]string, 0, len(secrets))
	for _, s := range secrets {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		unique = append(unique, s)
	}
	sort.Slice(unique, func(i, j int) bool {
		if len(unique[i]) != len(unique[j]) {
			return len(unique[i]) > len(unique[j])
		}
		return unique[i] < unique[j]
	})
	out := make([][]byte, len(unique))
	for i, s := range unique {
		out[i] = []byte(s)
	}
	return out
}

func redactWithSorted(s string, sorted [][]byte, firstByte *[256]bool) string {
	if s == "" || len(sorted) == 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	raw := []byte(s)
	n := len(raw)
	i := 0
	for i < n {
		if !firstByte[raw[i]] {
			start := i
			i++
			for i < n && !firstByte[raw[i]] {
				i++
			}
			b.Write(raw[start:i])
			continue
		}
		matched := false
		for _, sec := range sorted {
			if len(sec) <= n-i && bytes.HasPrefix(raw[i:], sec) {
				b.WriteString(RedactedPlaceholder)
				i += len(sec)
				matched = true
				break
			}
		}
		if !matched {
			b.WriteByte(raw[i])
			i++
		}
	}
	return b.String()
}

// tailRing retains only the last maxBytes bytes written in O(maxBytes) memory.
type tailRing struct {
	buf       []byte
	start     int
	size      int
	maxBytes  int
	truncated bool
}

func newTailRing(maxBytes int) tailRing {
	return tailRing{
		maxBytes: maxBytes,
	}
}

func (r *tailRing) write(p []byte) {
	if r.maxBytes <= 0 || len(p) == 0 {
		return
	}
	if len(p) >= r.maxBytes {
		if len(r.buf) < r.maxBytes {
			r.buf = make([]byte, r.maxBytes)
		}
		if r.size > 0 || len(p) > r.maxBytes {
			r.truncated = true
		}
		copy(r.buf, p[len(p)-r.maxBytes:])
		r.start = 0
		r.size = r.maxBytes
		return
	}

	if r.size+len(p) <= r.maxBytes && r.start == 0 && len(r.buf) < r.maxBytes {
		// Grow slice lazily until we actually approach maxBytes so short outputs allocate small buffers.
		r.buf = append(r.buf, p...)
		r.size = len(r.buf)
		return
	}

	if len(r.buf) < r.maxBytes {
		full := make([]byte, r.maxBytes)
		if r.size > 0 {
			r.copyOut(full[:r.size])
		}
		r.buf = full
		r.start = 0
	}

	writePos := (r.start + r.size) % r.maxBytes
	overflow := (r.size + len(p)) - r.maxBytes
	if overflow > 0 {
		r.truncated = true
		r.start = (r.start + overflow) % r.maxBytes
		r.size = r.maxBytes
	} else {
		r.size += len(p)
	}

	first := r.maxBytes - writePos
	if first >= len(p) {
		copy(r.buf[writePos:], p)
	} else {
		copy(r.buf[writePos:], p[:first])
		copy(r.buf[0:], p[first:])
	}
}

func (r *tailRing) reset(p []byte) {
	r.start = 0
	r.size = 0
	r.buf = r.buf[:0]
	r.truncated = false
	r.write(p)
}

func (r *tailRing) copyOut(dst []byte) {
	if r.size == 0 {
		return
	}
	if r.start == 0 {
		copy(dst, r.buf[:r.size])
		return
	}
	first := r.maxBytes - r.start
	if first >= r.size {
		copy(dst, r.buf[r.start:r.start+r.size])
		return
	}
	copy(dst, r.buf[r.start:])
	copy(dst[first:], r.buf[:r.size-first])
}

func (r *tailRing) rawString() string {
	if r.size == 0 {
		return ""
	}
	out := make([]byte, r.size)
	r.copyOut(out)
	return string(out)
}

func (r *tailRing) utf8String() string {
	if r.size == 0 {
		return ""
	}
	out := make([]byte, r.size)
	r.copyOut(out)
	if r.truncated {
		// Advance past at most 3 leading UTF-8 continuation bytes (10xxxxxx)
		// if truncation split a multibyte UTF-8 sequence.
		skip := 0
		for skip < len(out) && skip < 3 && (out[skip]&0xC0) == 0x80 {
			skip++
		}
		out = out[skip:]
	}
	return string(out)
}
