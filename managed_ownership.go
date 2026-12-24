package main

import (
	"maps"
	"path/filepath"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/boundary"
)

// Keep the protection boundary independent of successful content syncs.
// A locked vault can still acquire files and an editor may replace an inode
// without changing a single byte. Neither event advances bisync listings.
type protection struct {
	IDs      map[string]int
	Checksum string
}

func (p *profile) loadProtection(owners map[string]int) error {
	var prev protection
	if readJSON(filepath.Join(p.dir, "protected.json"), &prev) != nil || prev.IDs == nil || prev.Checksum != fingerprint(prev.IDs) {
		return errState
	}
	p.protected = prev.IDs
	maps.Copy(owners, prev.IDs)
	return nil
}

func saveProtection(dir string, ids map[string]int) error {
	return saveJSON(filepath.Join(dir, "protected.json"), protection{ids, fingerprint(ids)})
}

func (p *profile) inspectTree(owners map[string]int, persist, verified bool) error {
	current := map[string]int{}
	err := boundary.Walk(p.Sync.Local, p.paths, p.Filters.Exclude, func(rel, id string) error {
		if p.ignored(rel) {
			return nil
		}
		zone := 0
		for i, root := range p.paths {
			if below(rel, root) {
				zone = i + 1
				break
			}
		}
		if owner, known := owners[id]; known && owner != zone {
			return errBoundary
		}
		owners[id] = zone
		if zone != 0 {
			current[id] = zone
		}
		return nil
	})
	if err != nil {
		return errBoundary
	}
	// Keep observations through failed or partial attempts. Discard old IDs
	// only after successful reconciliation, never on a pending deletion.
	if !verified {
		maps.Copy(current, p.protected)
	}
	if persist && !maps.Equal(current, p.protected) {
		if err := saveProtection(p.dir, current); err != nil {
			return err
		}
	}
	p.protected = current
	return nil
}
