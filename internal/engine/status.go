package engine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type StatusRow struct {
	Env    string
	Slot   int
	SHA    string
	State  string
	Target string
}

// Status reports every slot with metadata plus where each link points. It is
// read-only: metadata is shown as stored, the target column is the truth. An
// environment that cannot be read gets one "invalid" row carrying the error.
func (e *Engine) Status() ([]StatusRow, error) {
	var refs []envRef
	for _, src := range e.cfg.Sources {
		refs = append(refs, e.seedRef(src))
	}
	entries, err := os.ReadDir(e.dataDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, ent := range entries {
		name := ent.Name()
		if !ent.IsDir() || name == SeedEnv || strings.HasPrefix(name, ".") {
			continue
		}
		ref := envRef{name: name, dir: filepath.Join(e.dataDir(), name)}
		for _, b := range e.basedirs() {
			if _, err := os.Lstat(filepath.Join(b, name)); err == nil {
				ref.link = filepath.Join(b, name)
				break
			}
		}
		refs = append(refs, ref)
	}

	var rows []StatusRow
	for _, ref := range refs {
		cur, target, err := readCurrent(ref.link, ref.dir)
		var metas map[int]*Metadata
		if err == nil {
			metas, err = loadMetas(ref.dir)
		}
		if err != nil {
			rows = append(rows, StatusRow{Env: ref.name, State: "invalid", Target: err.Error()})
			continue
		}
		slots := make([]int, 0, len(metas))
		for n := range metas {
			slots = append(slots, n)
		}
		sort.Ints(slots)
		for _, n := range slots {
			m := metas[n]
			row := StatusRow{Env: ref.name, Slot: n, SHA: m.SHA, State: string(m.State)}
			if n == cur {
				row.Target = target
			}
			rows = append(rows, row)
		}
		switch {
		case cur > 0 && metas[cur] == nil:
			rows = append(rows, StatusRow{Env: ref.name, Slot: cur, State: "unknown", Target: target})
		case cur == 0 && target != "":
			rows = append(rows, StatusRow{Env: ref.name, State: "dangling", Target: target})
		}
	}
	return rows, nil
}
