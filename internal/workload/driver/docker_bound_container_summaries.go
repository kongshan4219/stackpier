package driver

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
)

type boundSummaryMount struct {
	Type, Source, Name, Destination string
	RW                              *bool
}

type boundContainerSummary struct {
	ID     string
	Mounts []boundSummaryMount
	Labels map[string]string
}

// Walk all containers (including stopped ones) on the caller's already checked
// Engine connection, using its caller-selected version prefix (e.g. /v1.41).
// Never inspect a container. Only the ID set spans rows.
// The visitor checks mount semantics for its operation and stages observations;
// neither a row nor a match is authoritative until the entire exchange succeeds.
// On error the duplex owner must abort the stream, not drain it or reuse it.
func walkBoundContainerSummaries(ctx context.Context, stream io.ReadWriter, apiPrefix string, visit func(boundContainerSummary) error) error {
	return walkBoundJSON(ctx, stream, apiPrefix+"/containers/json?all=1", func(dec *json.Decoder) error {
		if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
			return incompleteVolumeInventory()
		}
		seen := make(map[string]bool)
		for dec.More() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var row boundContainerSummary
			if err := dec.Decode(&row); err != nil || !sha256HexPattern.MatchString(row.ID) || seen[row.ID] || row.Mounts == nil {
				return incompleteVolumeInventory()
			}
			seen[row.ID] = true
			if err := visit(row); err != nil {
				return err
			}
		}
		if tok, err := dec.Token(); err != nil || tok != json.Delim(']') {
			return incompleteVolumeInventory()
		}
		return nil
	})
}

// Consume one framed GET response on an already bound connection. walk must
// consume one JSON value. Only a successful walk through the real body EOF
// permits the caller to issue another request on this stream.
func walkBoundJSON(ctx context.Context, stream io.ReadWriter, path string, walk func(*json.Decoder) error) (err error) {
	defer func() {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
	}()
	// Bound the status line and headers. After HTTP framing is established,
	// lift that limit without losing any body bytes already buffered by r.
	wire := &io.LimitedReader{R: stream, N: 64 << 10}
	r := bufio.NewReader(wire)
	res, err := openBoundResponse(ctx, stream, r, http.MethodGet, path)
	if err != nil || res.StatusCode != http.StatusOK || res.Close {
		return incompleteVolumeInventory()
	}
	wire.N = math.MaxInt64
	body := &summaryBodyReader{ctx: ctx, body: res.Body}
	dec := json.NewDecoder(body)
	if err := walk(dec); err != nil {
		return err
	}
	// Require JSON whitespace through the real HTTP body EOF (including chunk
	// trailers). Don't decode or allocate a second value just to reject it.
	tail := bufio.NewReader(io.MultiReader(dec.Buffered(), body))
	for {
		b, err := tail.ReadByte()
		if err == io.EOF {
			break
		}
		if err != nil || b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			return incompleteVolumeInventory()
		}
	}
	// Body.Close on an unread body can block draining it; close only at EOF.
	if r.Buffered() != 0 || res.Body.Close() != nil {
		return incompleteVolumeInventory()
	}
	return nil
}

// A decoder may use the bytes from a (n>0, err) read and ask for more later.
// Don't let a subsequent EOF mask a framing error. ExecDuplex interrupts
// blocked I/O on cancellation; also stop decoding a continuously readable body.
type summaryBodyReader struct {
	ctx  context.Context
	body io.Reader
	err  error
}

func (r *summaryBodyReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.err != nil {
		return 0, r.err
	}
	n, err := r.body.Read(p)
	r.err = err
	return n, err
}
