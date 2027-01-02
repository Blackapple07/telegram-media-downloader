package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

type externalMatch struct {
	Path    string `json:"path"`
	State   string `json:"state"`
	Hash    string `json:"hash,omitempty"`
	Library string `json:"library,omitempty"`
}

func overlapDirs(x, y string) bool {
	for _, pair := range [][2]string{{x, y}, {y, x}} {
		rel, err := filepath.Rel(pair[0], pair[1])
		if err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

// Never trust a client path or cached digest to establish equality.
func verifiedDigest(ctx context.Context, root *os.Root, name string) (string, fs.FileInfo, error) {
	st, e := root.Lstat(name)
	if e != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return "", nil, fs.ErrInvalid
	}
	f, e := root.Open(name)
	if e != nil {
		return "", nil, e
	}
	defer f.Close()
	h, e := fileSHA256(ctx, f)
	if e != nil {
		return "", nil, e
	}
	now, e := f.Stat()
	if e != nil || !os.SameFile(st, now) || st.Size() != now.Size() || !st.ModTime().Equal(now.ModTime()) {
		return "", nil, fs.ErrInvalid
	}
	return h, now, nil
}

func (a *App) handleDedupExternal(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder string
		Picks  map[string]string
	}
	if decodeBody(w, r, &req) != nil {
		return
	}
	ctx := r.Context()
	scope, e := readDedupScope(r)
	if e != nil || scope.mode == "" || !filepath.IsAbs(req.Folder) {
		writeJSONError(w, 400, "Choose a scope and absolute folder")
		return
	}
	folder, e := filepath.EvalSymlinks(filepath.Clean(req.Folder))
	if e != nil || filepath.Dir(folder) == folder {
		writeJSONError(w, 400, "Invalid folder")
		return
	}
	blocked := []string{a.downloadsDir, a.dataDir}
	locs, e := a.archiveLocations(ctx)
	if e != nil {
		writeJSONError(w, 500, "Cannot check archive locations")
		return
	}
	for _, loc := range locs {
		blocked = append(blocked, loc.Path)
	}
	for _, dir := range blocked {
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			real = filepath.Clean(dir)
		}
		if overlapDirs(strings.ToLower(folder), strings.ToLower(real)) {
			writeJSONError(w, 400, "Choose a folder outside the library, data and archives")
			return
		}
	}
	src, e := os.OpenRoot(folder)
	if e != nil {
		writeJSONError(w, 400, "Cannot open source folder")
		return
	}
	defer src.Close()
	lib, e := os.OpenRoot(a.downloadsDir)
	if e != nil {
		writeJSONError(w, 409, "Downloads unavailable")
		return
	}
	defer lib.Close()
	filter, args := scope.filter()
	rows, e := a.db.Reader.QueryContext(ctx, `SELECT file_path,file_size FROM downloads WHERE status='completed' AND file_size>0`+filter, args...)
	if e != nil {
		writeJSONError(w, 500, "Library unavailable")
		return
	}
	bySize := map[int64][]string{}
	names := map[string]bool{}
	for rows.Next() {
		var p string
		var size int64
		if rows.Scan(&p, &size) != nil {
			rows.Close()
			writeJSONError(w, 500, "Cannot read catalogue")
			return
		}
		p = filepath.FromSlash(p)
		bySize[size] = append(bySize[size], p)
		names[strings.ToLower(filepath.Base(p))] = true
	}
	rows.Close()
	if rows.Err() != nil {
		writeJSONError(w, 500, "Cannot read catalogue")
		return
	}
	moving := len(req.Picks) > 0
	if moving && a.mediaWritable(ctx) != nil {
		writeJSONError(w, 409, "Storage unavailable")
		return
	}
	var nonce [12]byte
	if _, e = rand.Read(nonce[:]); e != nil {
		writeJSONError(w, 500, "Cannot create batch")
		return
	}
	batch := ".tgdl-duplicates-" + hex.EncodeToString(nonce[:])
	created := false
	results := []externalMatch{}
	cached := map[string]string{}
	inspect := func(path string, st fs.FileInfo) externalMatch {
		item := externalMatch{Path: path, State: "only"}
		if names[strings.ToLower(st.Name())] {
			item.State = "different"
		}
		options := bySize[st.Size()]
		if len(options) == 0 {
			return item
		}
		name := filepath.FromSlash(path)
		sum, original, err := verifiedDigest(ctx, src, name)
		if err != nil {
			item.State = "error"
			return item
		}
		for _, other := range options {
			h, ok := cached[other]
			var target fs.FileInfo
			if !ok || moving {
				h, target, err = verifiedDigest(ctx, lib, other)
				if err != nil {
					item.State = "error"
					continue
				}
				cached[other] = h
			}
			if h != sum {
				continue
			}
			item.Hash = sum
			item.Library = filepath.ToSlash(other)
			item.State = "same"
			if !moving {
				return item
			}
			item.State = "error"
			if req.Picks[path] != sum || os.SameFile(original, target) || ctx.Err() != nil {
				return item
			}
			now, err := src.Lstat(name)
			if err != nil || !os.SameFile(now, original) || now.Size() != original.Size() || !now.ModTime().Equal(original.ModTime()) {
				return item
			}
			if !created {
				if src.Mkdir(batch, 0700) != nil {
					return item
				}
				created = true
			}
			dest := filepath.Join(batch, name)
			if src.MkdirAll(filepath.Dir(dest), 0700) != nil {
				return item
			}
			if _, err := src.Lstat(dest); !errors.Is(err, fs.ErrNotExist) {
				return item
			}
			if src.Rename(name, dest) == nil {
				item.State = "moved"
			}
			return item
		}
		return item
	}
	e = fs.WalkDir(src.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if path == "." {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() || strings.HasSuffix(d.Name(), ".part") || moving && req.Picks[path] == "" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() == 0 {
			return nil
		}
		if len(results) >= importMaxFiles {
			return errors.New("too many files")
		}
		results = append(results, inspect(path, info))
		return nil
	})
	if !created {
		batch = ""
	}
	if e != nil && !moving {
		writeJSONError(w, 400, "Cannot complete folder scan")
		return
	}
	writeJSON(w, 200, map[string]any{"files": results, "batch": batch, "partial": e != nil})
}
