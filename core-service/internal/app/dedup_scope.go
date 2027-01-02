package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type dedupScope struct {
	mode, kind string
	groups     []string
}

func readDedupScope(r *http.Request) (dedupScope, error) {
	q := r.URL.Query()
	s := dedupScope{q.Get("scope"), q.Get("kind"), q["groupId"]}
	switch s.mode {
	case "", "global", "group", "topic":
	default:
		return s, errors.New("invalid scope")
	}
	switch s.kind {
	case "", "photo", "video", "audio", "document":
	default:
		return s, errors.New("invalid type")
	}
	for _, id := range s.groups {
		if strings.TrimSpace(id) == "" {
			return s, errors.New("invalid group")
		}
	}
	sort.Strings(s.groups)
	return s, nil
}

func (s dedupScope) key() string {
	b, _ := json.Marshal([]any{s.mode, s.kind, s.groups})
	return string(b)
}

func (s dedupScope) filter() (string, []any) {
	var where string
	var args []any
	if len(s.groups) > 0 {
		b, _ := json.Marshal(s.groups)
		where += " AND group_id IN (SELECT value FROM json_each(?))"
		args = append(args, string(b))
	}
	if s.kind != "" {
		where += " AND " + singleDisplayTypeSQL + "=?"
		args = append(args, s.kind)
	}
	if s.mode != "" {
		where += " AND file_path IS NOT NULL AND file_path<>'' AND substr(file_path,1,12)<>'_clusterref/'"
	}
	return where, args
}

func (a *App) handleDedupGroups(w http.ResponseWriter, r *http.Request) {
	rows, err := a.db.Reader.QueryContext(r.Context(), `SELECT group_id,COALESCE(MAX(NULLIF(group_name,'')),group_id),COUNT(*) FROM downloads WHERE file_path<>'' GROUP BY group_id ORDER BY 2 COLLATE NOCASE`)
	if err != nil {
		writeJSONError(w, 500, "Cannot read groups")
		return
	}
	defer rows.Close()
	groups := []map[string]any{}
	seen := map[string]bool{}
	for rows.Next() {
		var id, name string
		var n int
		if rows.Scan(&id, &name, &n) != nil {
			writeJSONError(w, 500, "Cannot read group")
			return
		}
		seen[id] = true
		groups = append(groups, map[string]any{"id": id, "name": name, "count": n})
	}
	if rows.Err() != nil {
		writeJSONError(w, 500, "Cannot read groups")
		return
	}
	if cfg, err := a.config.Load(r.Context()); err == nil {
		for id, g := range configuredGroups(cfg) {
			if !seen[id] {
				name := toString(g["name"])
				if name == "" {
					name = id
				}
				groups = append(groups, map[string]any{"id": id, "name": name, "count": 0})
			}
		}
	}
	writeJSON(w, 200, map[string]any{"groups": groups})
}

// Check both the requested scope and the surviving copy against the current
// catalogue. Shared paths must not expand a selection to another chat.
func (a *App) checkDedupSelection(ctx context.Context, s dedupScope, ids map[int64]bool) error {
	sets, err := a.loadDedupSets(ctx, s)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(a.downloadsDir)
	if err != nil {
		return err
	}
	defer root.Close()
	found := 0
	for _, set := range sets {
		files := set["files"].([]map[string]any)
		touched := false
		for _, f := range files {
			if ids[f["id"].(int64)] {
				touched = true
				found++
			}
		}
		if !touched {
			continue
		}
		kept := false
		for _, f := range files {
			selected := ids[f["id"].(int64)]
			if !selected && kept {
				continue
			}
			p := filepath.FromSlash(toString(f["filePath"]))
			digest, st, e := verifiedDigest(ctx, root, p)
			if e != nil || digest != set["hash"] || st.Size() != f["fileSize"] {
				if selected {
					return errors.New("A selected file changed. Scan again.")
				}
				continue
			}
			if !selected {
				kept = true
			}
		}
		if !kept {
			return errors.New("Keep at least one available file per set")
		}
	}
	if found != len(ids) {
		return errors.New("Selection outside current duplicate sets. Refresh and try again.")
	}
	return nil
}
