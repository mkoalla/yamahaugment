package store

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// moves valid (good parse) files from dir into s' uploads
func Import(ctx context.Context, s Creator, dir string) (imported, failed int, err error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, err
	}
	for _, e := range ents {
		if err := ctx.Err(); err != nil {
			return imported, failed, err
		}
		name := e.Name()
		if !e.Type().IsRegular() || strings.HasPrefix(name, ".") {
			continue
		}
		path := filepath.Join(dir, name)
		start := time.Now()
		m, err := importFile(ctx, s, path, name)
		if err != nil {
			failed++
			log.Printf("store: import %s: not imported, left in place: %v", path, err)
			continue
		}
		imported++
		if err := os.Remove(path); err != nil {
			log.Printf("store: import %s: stored as %s but couldn't remove the original: %v", path, m.ID, err)
			continue
		}
		switch {
		case m.Created.Before(start): // already stored (maybe by this same run); Put returned that entry
			log.Printf("store: import %s: already stored as %s (%q), removed the duplicate", path, m.ID, m.Name)
		case len(m.Warnings) > 0:
			log.Printf("store: import %s: imported as %s (%v), with warnings: %s", path, m.ID, m.Duration.Round(time.Second), strings.Join(m.Warnings, "; "))
		default:
			log.Printf("store: import %s: imported as %s (%v)", path, m.ID, m.Duration.Round(time.Second))
		}
	}
	return imported, failed, nil
}

func importFile(ctx context.Context, s Creator, path, name string) (Meta, error) {
	f, err := os.Open(path)
	if err != nil {
		return Meta{}, err
	}
	defer f.Close() //nolint
	return Put(ctx, s, name, "manual", f)
}
