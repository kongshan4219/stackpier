package driver

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
)

// Recognize plain Compose v2 status records, not arbitrary lines containing
// a status word. Older clients omit "Image" on pull records. Capture only the
// resource class and status, never the name, path, image, or layer identifier.
var composeRecord = regexp.MustCompile(`^ *(?:(Image|Container|Network|Volume) +)?[a-zA-Z0-9][a-zA-Z0-9_./:@-]* +([A-Za-z]+) *\r?$`)
var imageStates = map[string]string{"Pulling": "pulling", "Pulled": "pulled"}
var resourceStates = map[string]string{"Creating": "creating", "Created": "created", "Removing": "removing", "Removed": "removed"}
var containerStates = map[string]string{
	"Starting": "starting", "Started": "started", "Stopping": "stopping", "Stopped": "stopped",
	"Restarting": "restarting", "Restarted": "restarted", "Recreating": "recreating", "Recreated": "recreated",
	"Running": "running", "Waiting": "waiting", "Healthy": "healthy", "Exited": "exited",
}

func composeRecordState(line []byte) string {
	m := composeRecord.FindSubmatch(line)
	if m == nil {
		return ""
	}
	switch string(m[1]) {
	case "", "Image":
		return imageStates[string(m[2])]
	case "Container":
		if state := containerStates[string(m[2])]; state != "" {
			return state
		}
	}
	return resourceStates[string(m[2])]
}

// Share counts and the diagnostic budget across the action. Only complete
// records from the SAME pipe count; buffering and overflow are per pipe.
type composeProgress struct {
	step   string // local driver constant, never command text
	dst    io.Writer
	warned bool
	counts map[string]uint64
	err    error
}

func (p *composeProgress) withheld() {
	if !p.warned && p.err == nil {
		p.warned = true
		_, p.err = fmt.Fprintf(p.dst, "[compose] %s: unrecognized output withheld\n", p.step)
	}
}

type composePipe struct {
	*composeProgress
	line     []byte
	dropping bool
}

func (p *composeProgress) record(line []byte) {
	state := composeRecordState(line)
	if state == "" {
		p.withheld()
		return
	}
	if p.counts == nil {
		p.counts = make(map[string]uint64)
	}
	p.counts[state]++
	// Report the first observation immediately and sample repeated events at
	// powers of two. Even a flood of well-formed lines cannot flood task logs.
	if n := p.counts[state]; n&(n-1) == 0 {
		_, p.err = fmt.Fprintf(p.dst, "[compose] %s: state=%s count=%d\n", p.step, state, n)
	}
}

// Merged-only executors can report that output arrived, but cannot attest a line.
func (p *composeProgress) Write(b []byte) (int, error) {
	if len(b) > 0 {
		p.withheld()
	}
	return len(b), p.err
}

func (p *composePipe) Write(b []byte) (int, error) {
	const maxLine = 1024
	n := len(b)
	for len(b) > 0 && p.err == nil {
		part, rest, complete := bytes.Cut(b, []byte{'\n'})
		if !p.dropping {
			if len(part) > maxLine-len(p.line) {
				p.dropping = true
				p.withheld()
			} else {
				p.line = append(p.line, part...)
			}
		}
		if complete {
			if !p.dropping {
				p.record(p.line)
			}
			p.dropping = false
			p.line = p.line[:0]
		}
		b = rest
	}
	return n - len(b), p.err
}

// EOF (including command interruption) is not a record delimiter.
func (p *composePipe) endPipe() {
	if len(p.line) != 0 {
		p.withheld()
	}
	p.line = p.line[:0]
	p.dropping = false
}
