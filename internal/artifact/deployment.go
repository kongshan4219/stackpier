package artifact

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

// Reserve serializes the short configuration/admission check with template
// mutation. Queued or running deployments instead hold durable version refs.
func (p *Projects) Reserve(name string) (func(), error) { return p.acquire(name) }

// Chain returns only published, indexed versions. A zero target selects the
// latest. A running task always uses the explicit version fixed at admission.
func (p *Projects) Chain(ctx context.Context, name string, from, to int64) ([]Version, error) {
	item, _, err := p.project(ctx, name)
	if err != nil {
		return nil, err
	}
	if item.Missing {
		return nil, conflict("directory_missing")
	}
	if item.Latest == nil {
		return nil, conflict("not_registered")
	}
	if to == 0 {
		to = *item.Latest
	}
	if from == 0 {
		from = to
	}
	h, err := p.historyFrom(ctx, name, p.dir(name), from)
	if err != nil {
		return nil, err
	}
	if h.latest() == nil || h.latest().Number != *item.Latest {
		return nil, conflict("history_conflict")
	}
	var chain []Version
	for _, v := range h.Versions {
		if v.Number < from || v.Number > to {
			continue
		}
		if v.State != "complete" {
			return nil, conflict("snapshot_unavailable")
		}
		chain = append(chain, v.manifest)
	}
	if len(chain) == 0 || chain[0].Number != from || chain[len(chain)-1].Number != to {
		return nil, conflict("history_missing")
	}
	return chain, nil
}

func (p *Projects) OpenSnapshot(name string, version int64, rel string) (io.ReadCloser, error) {
	if validateName(name) != nil || version <= 0 || validatePath(rel) != nil {
		return nil, invalid("invalid_path", rel)
	}
	base := filepath.Join(p.dir(name), historyDir, strconv.FormatInt(version, 10))
	if _, _, err := checkNode(base, true, p.mount); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	file := filepath.FromSlash(rel)
	st, _, err := checkNode(filepath.Join(base, file), false, p.mount)
	if err != nil {
		return nil, err
	}
	f, err := root.Open(file)
	if err != nil {
		return nil, err
	}
	actual, err := f.Stat()
	if err != nil || !os.SameFile(st, actual) {
		f.Close()
		return nil, conflict("content_changed")
	}
	return f, nil
}
