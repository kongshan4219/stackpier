package task

import (
	"bytes"
	"errors"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/kongshan4219/stackpier/internal/config"
)

const redactWriteChunkSize = 32 * 1024

var redactedPlaceholderBytes = []byte(RedactedPlaceholder)
var errSecretRegistration = errors.New("task secrets must be registered once before writing output")

// matcher examines every possible start, including starts inside an earlier match.
// covered counts bytes still inside the current union of overlapping matches.
type matcher struct {
	byStart [256][][]byte
	covered int
}

func (m *matcher) register(secrets []string) []string {
	var unique []string
	seen := make(map[string]bool, len(secrets))
	for _, s := range secrets {
		if s != "" && !seen[s] {
			seen[s] = true
			unique = append(unique, s)
			m.byStart[s[0]] = append(m.byStart[s[0]], []byte(s))
		}
	}
	return unique
}

// scan returns the consumed prefix. A partial candidate stays pending until more input or EOF.
func (m *matcher) scan(p []byte, eof bool, write func([]byte)) int {
	pos, plain := 0, 0
	for pos < len(p) {
		rem := p[pos:]
		longest := 0
		partial := false
		for _, secret := range m.byStart[rem[0]] {
			if bytes.HasPrefix(rem, secret) {
				longest = max(longest, len(secret))
			} else if !eof && bytes.HasPrefix(secret, rem) {
				partial = true
				break
			}
		}
		if partial {
			break
		}
		if longest > 0 || m.covered > 0 {
			if plain < pos {
				write(p[plain:pos])
			}
			if m.covered == 0 {
				write(redactedPlaceholderBytes)
			}
			m.covered = max(m.covered, longest) - 1
			plain = pos + 1
		}
		pos++
	}
	if plain < pos {
		write(p[plain:pos])
	}
	return pos
}

// RedactString replaces each union of overlapping secret matches with one placeholder.
func RedactString(s string, secrets ...string) string {
	if s == "" || len(secrets) == 0 {
		return s
	}
	var m matcher
	m.register(secrets)
	var out strings.Builder
	m.scan([]byte(s), true, func(p []byte) { out.Write(p) })
	return out.String()
}

// OutputBuffer stores a bounded redacted tail. Register all secrets together before writing.
type OutputBuffer struct {
	mu              sync.Mutex
	matcher         matcher
	secrets         []string
	sealed, closed  bool
	registrationErr error
	pending         []byte
	tail            tailRing
	version         uint64
}

func NewOutputBuffer(maxBytes int, secrets ...string) *OutputBuffer {
	if maxBytes <= 0 {
		maxBytes = config.DefaultTaskOutputMaxBytes
	}
	b := &OutputBuffer{tail: tailRing{maxBytes: maxBytes}}
	if len(secrets) > 0 {
		b.AddSecrets(secrets...)
	}
	return b
}

// AddSecrets registers the full set once, before the first nonempty Write or Flush.
// Constructor secrets count as registration. A violation disables subsequent writes.
func (b *OutputBuffer) AddSecrets(secrets ...string) error {
	if b == nil {
		return errSecretRegistration
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sealed || b.closed {
		b.registrationErr = errSecretRegistration
		return b.registrationErr
	}
	b.sealed = true
	b.secrets = b.matcher.register(secrets)
	return nil
}

// Secrets returns a copy of the registered nonempty secrets.
func (b *OutputBuffer) Secrets() []string {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.secrets...)
}

func (b *OutputBuffer) Write(p []byte) (int, error) {
	if b == nil {
		return len(p), nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.registrationErr != nil {
		return 0, b.registrationErr
	}
	if b.closed {
		return 0, errors.New("task output is closed")
	}
	if len(p) == 0 {
		return 0, nil
	}
	b.sealed = true
	if len(b.secrets) == 0 {
		b.tail.write(p)
		b.version++
		return len(p), nil
	}
	n := len(p)
	for len(p) > 0 {
		size := min(redactWriteChunkSize, len(p))
		b.pending = append(b.pending, p[:size]...)
		p = p[size:]
		used := b.matcher.scan(b.pending, false, b.tail.write)
		remaining := copy(b.pending, b.pending[used:])
		b.pending = b.pending[:remaining]
		if used > 0 {
			b.version++
		}
	}
	return n, nil
}

// Flush closes the stream and commits the remaining redacted bytes.
func (b *OutputBuffer) Flush() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	if len(b.pending) > 0 {
		if b.registrationErr == nil {
			b.matcher.scan(b.pending, true, b.tail.write)
		}
		b.pending = nil
		b.version++
	}
	return b.registrationErr
}

// Snapshot returns complete UTF-8 sequences from the committed tail within its byte budget.
func (b *OutputBuffer) Snapshot() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]byte, b.tail.size)
	b.tail.copyOut(out)
	if len(b.secrets) == 0 {
		return strings.ToValidUTF8(string(out), "")
	}
	// Keep the latest contiguous run of complete runes. Joining two runs
	// across a malformed byte could recreate a secret after redaction.
	var start, end int
	for pos := 0; pos < len(out); {
		r, size := utf8.DecodeRune(out[pos:])
		if r != utf8.RuneError || size != 1 {
			if pos != end {
				start = pos
			}
			end = pos + size
		}
		pos += size
	}
	return string(out[start:end])
}

func (b *OutputBuffer) String() string { return b.Snapshot() }

func (b *OutputBuffer) Version() uint64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.version
}

// tailRing retains only the last maxBytes bytes written in O(maxBytes) memory.
type tailRing struct {
	buf      []byte
	start    int
	size     int
	maxBytes int
}

func (r *tailRing) write(p []byte) {
	if r.maxBytes <= 0 || len(p) == 0 {
		return
	}
	if len(p) >= r.maxBytes {
		if len(r.buf) < r.maxBytes {
			r.buf = make([]byte, r.maxBytes)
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
