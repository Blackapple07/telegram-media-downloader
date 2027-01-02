package app

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/botnick/telegram-media-downloader/core-service/internal/download"
	"github.com/botnick/telegram-media-downloader/core-service/internal/ws"
)

var reMessageID = regexp.MustCompile(`_(\d+)(?:_[0-9a-fA-F]{32})?\.[^.]+$`)
var reTopicFolder = regexp.MustCompile(`^(.+) \(([0-9]+)\)$`)

func registerMaintenanceRoutes(mux *http.ServeMux, a *App) {
	admin := func(h http.HandlerFunc) http.Handler { return a.requireAdmin(http.HandlerFunc(h)) }
	mux.Handle("POST /api/maintenance/db/integrity", admin(a.handleDBIntegrity))
	mux.Handle("GET /api/maintenance/db/integrity/status", admin(a.handleDBIntegrityStatus))
	mux.Handle("POST /api/maintenance/files/verify", admin(a.handleFilesVerify))
	mux.Handle("GET /api/maintenance/files/verify/status", admin(a.handleFilesVerifyStatus))
	mux.Handle("GET /api/maintenance/files/verify/stats", admin(a.handleFilesVerifyStats))
	mux.Handle("POST /api/maintenance/reindex", admin(a.handleReindex))
	mux.Handle("GET /api/maintenance/reindex/status", admin(a.handleReindexStatus))
	mux.Handle("GET /api/maintenance/reindex/stats", admin(a.handleReindexStats))
	mux.Handle("POST /api/maintenance/db/vacuum", admin(a.handleDBVacuum))
	mux.Handle("GET /api/maintenance/db/vacuum/status", admin(a.handleDBVacuumStatus))
	mux.Handle("GET /api/maintenance/disk-rotator/status", admin(a.handleDiskRotatorStatus))
}

func maintenanceIdleStatus(kind string) map[string]any {
	return map[string]any{"attempts": 0, "durationMs": 0, "error": nil, "failures": 0, "finishedAt": 0, "kind": kind, "progress": map[string]any{}, "result": nil, "running": false, "stage": "idle", "startedAt": 0, "successes": 0}
}

func (a *App) handleDBIntegrityStatus(w http.ResponseWriter, _ *http.Request) {
	a.maintenanceMu.Lock()
	v := cloneConfigValue(a.dbIntegrityStatus)
	a.maintenanceMu.Unlock()
	writeJSON(w, http.StatusOK, v)
}

func (a *App) handleDBIntegrity(w http.ResponseWriter, r *http.Request) {
	a.maintenanceMu.Lock()
	if a.dbIntegrityStatus["running"] == true {
		a.maintenanceMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "An integrity check is already running", "code": "ALREADY_RUNNING"})
		return
	}
	attempts, _ := a.dbIntegrityStatus["attempts"].(int)
	successes, _ := a.dbIntegrityStatus["successes"].(int)
	status := maintenanceIdleStatus("dbIntegrity")
	started := time.Now()
	status["attempts"], status["running"], status["stage"], status["startedAt"] = attempts+1, true, "checking", started.UnixMilli()
	a.dbIntegrityStatus = cloneConfigValue(status).(map[string]any)
	a.maintenanceMu.Unlock()
	if !a.launchMaintenance(func() { a.runDBIntegrity(a.ctx, status, started, successes) }) {
		writeJSONError(w, http.StatusServiceUnavailable, "server is stopping")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"started": true, "success": true})
}

func (a *App) runDBIntegrity(_ context.Context, status map[string]any, started time.Time, previousSuccesses int) {
	a.hub.Broadcast(ws.Event{Type: "db_integrity_progress", Flat: true, Payload: map[string]any{"stage": "checking"}})
	messages := []string{}
	rows, err := a.db.Reader.Query("PRAGMA integrity_check")
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var msg string
			if rows.Scan(&msg) == nil && msg != "" {
				messages = append(messages, msg)
			}
		}
		err = rows.Err()
	}
	if len(messages) == 0 && err == nil {
		messages = []string{"ok"}
	}
	ok := err == nil && len(messages) == 1 && messages[0] == "ok"
	finished := time.Now()
	result := map[string]any{"messages": messages, "ok": ok}
	status["running"], status["stage"], status["finishedAt"], status["durationMs"], status["successes"], status["result"] = false, "done", finished.UnixMilli(), finished.Sub(started).Milliseconds(), previousSuccesses+1, result
	if err != nil {
		status["error"] = err.Error()
		status["failures"] = 1
	}
	a.maintenanceMu.Lock()
	a.dbIntegrityStatus = cloneConfigValue(status).(map[string]any)
	a.maintenanceMu.Unlock()
	a.hub.Broadcast(ws.Event{Type: "db_integrity_done", Flat: true, Payload: map[string]any{"durationMs": finished.Sub(started).Milliseconds(), "kind": "dbIntegrity", "messages": messages, "ok": ok}})
}

func (a *App) handleFilesVerifyStatus(w http.ResponseWriter, _ *http.Request) {
	a.maintenanceMu.Lock()
	v := cloneConfigValue(a.filesVerifyStatus)
	a.maintenanceMu.Unlock()
	writeJSON(w, http.StatusOK, v)
}

func (a *App) handleFilesVerifyStats(w http.ResponseWriter, _ *http.Request) {
	a.maintenanceMu.Lock()
	var last any
	if a.filesVerifyLastRun != nil {
		last = cloneConfigValue(a.filesVerifyLastRun)
	}
	a.maintenanceMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"lastRun": last})
}

// An invalid selection must never fall back to a library-wide operation.
func maintenanceGroups(r *http.Request) ([]string, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	ids := q["groupId"]
	if err != nil || q.Get("selected") == "1" && len(ids) == 0 {
		return nil, errors.New("Invalid group selection")
	}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			return nil, errors.New("Empty group ID")
		}
	}
	return ids, nil
}

type reindexOwner struct{ id, name string }

// Files discovered on disk don't have a chat ID. Use both configured names
// and previous paths, but never guess if a root belongs to multiple chats.
func (a *App) selectedRoots(ctx context.Context, ids []string) (map[string]reindexOwner, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	config, err := a.config.Load(ctx)
	if err != nil {
		return nil, err
	}
	owners := map[string]reindexOwner{}
	conflicts := map[string]bool{}
	add := func(dir, id, name string) {
		if dir == "" || id == "" {
			return
		}
		if prev, ok := owners[dir]; ok {
			if prev.id != id {
				conflicts[dir] = true
			}
			return
		}
		owners[dir] = reindexOwner{id, name}
	}
	for id, g := range configuredGroups(config) {
		name := toString(g["name"])
		if name == "" {
			name = id
		}
		add(download.GroupFolder(id, name), id, name)
		add(name, id, name)
	}
	rows, err := a.db.Reader.QueryContext(ctx, `SELECT group_id,COALESCE(group_name,group_id),file_path FROM downloads WHERE file_path<>''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, stored string
		if err := rows.Scan(&id, &name, &stored); err != nil {
			return nil, err
		}
		if rel, ok := catalogRel(stored); ok {
			if dir, _, ok := strings.Cut(filepath.ToSlash(rel), "/"); ok && dir != "_clusterref" {
				add(dir, id, name)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(a.downloadsDir)
	if err != nil {
		return nil, err
	}
	wanted := map[string]bool{}
	for _, id := range ids {
		wanted[id] = true
	}
	roots := map[string]reindexOwner{}
	for _, entry := range entries {
		dir := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(dir, ".") || dir == trashDir || conflicts[dir] {
			continue
		}
		owner := owners[dir]
		if _, ok := wanted[owner.id]; ok {
			roots[dir] = owner
			wanted[owner.id] = false
		}
	}
	for _, missing := range wanted {
		if missing {
			return nil, errors.New("No unambiguous download folder for the selected chat")
		}
	}
	return roots, nil
}

func (a *App) handleFilesVerify(w http.ResponseWriter, r *http.Request) {
	groups, err := maintenanceGroups(r)
	if err != nil {
		writeJSONError(w, 400, err.Error())
		return
	}

	a.maintenanceMu.Lock()
	if a.filesVerifyStatus["running"] == true || a.filesSweeping.Load() {
		a.maintenanceMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "A file verification is already running", "code": "ALREADY_RUNNING"})
		return
	}
	attempts, _ := a.filesVerifyStatus["attempts"].(int)
	successes, _ := a.filesVerifyStatus["successes"].(int)
	status := maintenanceIdleStatus("filesVerify")
	started := time.Now()
	status["attempts"], status["running"], status["stage"], status["startedAt"] = attempts+1, true, "scanning", started.UnixMilli()
	a.filesVerifyStatus = cloneConfigValue(status).(map[string]any)
	a.maintenanceMu.Unlock()
	if !a.launchMaintenance(func() { a.runFilesVerify(status, started, successes, groups...) }) {
		writeJSONError(w, http.StatusServiceUnavailable, "server is stopping")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"started": true, "success": true})
}

// runFilesVerify is the manual run of the integrity sweep: unlike the
// periodic pass it prunes even when most of the library looks missing,
// because an operator asked for it.
func (a *App) runFilesVerify(status map[string]any, started time.Time, previousSuccesses int, groups ...string) {
	var lastPush time.Time
	progress := func(processed, total int, stage string, r integrityResult) {
		p := map[string]any{"processed": processed, "pruned": r.Pruned, "scanned": r.Scanned, "sizeFixed": r.SizeFixed, "stage": stage, "total": total}
		a.maintenanceMu.Lock()
		status["stage"], status["progress"] = stage, p
		a.filesVerifyStatus = cloneConfigValue(status).(map[string]any)
		a.maintenanceMu.Unlock()
		if processed == 0 || processed == total || time.Since(lastPush) >= 250*time.Millisecond {
			lastPush = time.Now()
			a.hub.Broadcast(ws.Event{Type: "files_verify_progress", Flat: true, Payload: p})
		}
	}
	res, err := a.sweepIntegrity(a.ctx, false, progress, groups...)
	if err == nil && res.Reason == "already_running" {
		err = errors.New("a file verification is already running")
	}
	if res.Pruned == 0 {
		// The sweep announces its prunes; the dashboard still expects the
		// summary event after every manual run.
		a.hub.Broadcast(ws.Event{Type: "integrity_swept", Flat: true, Payload: map[string]any{"pruned": 0, "scanned": res.Scanned}})
	}
	result := map[string]any{"pruned": res.Pruned, "scanned": res.Scanned, "sizeFixed": res.SizeFixed}
	if res.Skipped {
		result["skipped"], result["reason"] = true, res.Reason
	}
	finished := time.Now()
	a.maintenanceMu.Lock()
	status["running"], status["stage"], status["finishedAt"], status["durationMs"], status["successes"] = false, "done", finished.UnixMilli(), finished.Sub(started).Milliseconds(), previousSuccesses+1
	status["progress"] = map[string]any{"processed": res.Scanned, "pruned": res.Pruned, "scanned": res.Scanned, "sizeFixed": res.SizeFixed, "stage": "done", "total": res.Scanned}
	status["result"] = result
	if err != nil {
		status["error"] = err.Error()
		status["failures"] = 1
		status["successes"] = previousSuccesses
	}
	a.filesVerifyStatus = cloneConfigValue(status).(map[string]any)
	// The old dashboard summary intentionally reports removed from its
	// persisted result, while the live status exposes pruned.
	a.filesVerifyLastRun = map[string]any{"finishedAt": finished.UnixMilli(), "removed": 0, "scanned": res.Scanned}
	a.maintenanceMu.Unlock()
	a.hub.Broadcast(ws.Event{Type: "files_verify_progress", Flat: true, Payload: status["progress"]})
	done := map[string]any{"durationMs": finished.Sub(started).Milliseconds(), "kind": "filesVerify", "pruned": res.Pruned, "scanned": res.Scanned, "sizeFixed": res.SizeFixed}
	if err != nil {
		done["error"] = err.Error()
	}
	if res.Skipped {
		done["skipped"], done["reason"] = true, res.Reason
	}
	a.hub.Broadcast(ws.Event{Type: "files_verify_done", Flat: true, Payload: done})
}

func (a *App) handleReindexStatus(w http.ResponseWriter, _ *http.Request) {
	a.maintenanceMu.Lock()
	v := cloneConfigValue(a.reindexStatus)
	a.maintenanceMu.Unlock()
	writeJSON(w, http.StatusOK, v)
}

func (a *App) handleReindexStats(w http.ResponseWriter, _ *http.Request) {
	a.maintenanceMu.Lock()
	var last any
	if a.reindexLastRun != nil {
		last = cloneConfigValue(a.reindexLastRun)
	}
	a.maintenanceMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"lastRun": last})
}

func (a *App) handleReindex(w http.ResponseWriter, r *http.Request) {
	groups, err := maintenanceGroups(r)
	if err != nil {
		writeJSONError(w, 400, err.Error())
		return
	}

	if a.purgePending() {
		writeJSON(w, http.StatusConflict, map[string]any{"error": errPurgePending.Error(), "code": "PURGE_IN_PROGRESS"})
		return
	}
	roots, err := a.selectedRoots(r.Context(), groups)
	if err != nil {
		writeJSON(w, 409, map[string]any{"error": "Cannot identify a unique folder for each selected chat", "code": "NO_GROUP_FOLDER"})
		return
	}
	a.maintenanceMu.Lock()
	if a.reindexStatus["running"] == true {
		a.maintenanceMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "A re-index is already running", "code": "ALREADY_RUNNING"})
		return
	}
	attempts, _ := a.reindexStatus["attempts"].(int)
	successes, _ := a.reindexStatus["successes"].(int)
	status := maintenanceIdleStatus("reindex")
	started := time.Now()
	status["attempts"], status["running"], status["stage"], status["startedAt"] = attempts+1, true, "walking", started.UnixMilli()
	a.reindexStatus = cloneConfigValue(status).(map[string]any)
	a.maintenanceMu.Unlock()
	if !a.launchMaintenance(func() { a.runReindexScoped(a.ctx, status, started, successes, roots) }) {
		writeJSONError(w, http.StatusServiceUnavailable, "server is stopping")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true})
}

func (a *App) runReindex(ctx context.Context, status map[string]any, started time.Time, previousSuccesses int) {
	a.runReindexScoped(ctx, status, started, previousSuccesses, nil)
}
func (a *App) runReindexScoped(ctx context.Context, status map[string]any, started time.Time, previousSuccesses int, roots map[string]reindexOwner) {
	a.mediaMu.RLock()
	defer a.mediaMu.RUnlock()
	if err := a.mediaWritable(ctx); err != nil {
		a.maintenanceMu.Lock()
		status["running"], status["stage"], status["error"] = false, "error", err.Error()
		status["finishedAt"], status["durationMs"] = time.Now().UnixMilli(), time.Since(started).Milliseconds()
		status["failures"] = jobCount(status["failures"]) + 1
		a.reindexStatus = cloneConfigValue(status).(map[string]any)
		a.maintenanceMu.Unlock()
		a.hub.Broadcast(ws.Event{Type: "reindex_done", Flat: true, Payload: map[string]any{"error": err.Error(), "kind": "reindex", "durationMs": time.Since(started).Milliseconds()}})
		return
	}
	config, _ := a.config.Load(ctx)
	groupNames := map[string]string{}
	groupIDs := map[string]string{}
	if groups, ok := config["groups"].([]any); ok {
		for _, raw := range groups {
			if g, ok := raw.(map[string]any); ok {
				id, name := strings.TrimSpace(toString(g["id"])), toString(g["name"])
				if id != "" {
					if name == "" {
						name = id
					}
					groupNames[name], groupIDs[name] = name, id
					folder := download.GroupFolder(id, name)
					groupNames[folder], groupIDs[folder] = name, id
				}
			}
		}
	}
	root := a.downloadsDir
	entries, _ := os.ReadDir(root)
	groupDirs := make([]string, 0)
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") && entry.Name() != trashDir {
			if roots != nil {
				owner, ok := roots[entry.Name()]
				if !ok {
					continue
				}
				groupIDs[entry.Name()], groupNames[entry.Name()] = owner.id, owner.name
			}
			groupDirs = append(groupDirs, entry.Name())
		}
	}
	sort.Strings(groupDirs)
	totalGroups := len(groupDirs)
	status["total"] = totalGroups
	a.hub.Broadcast(ws.Event{Type: "reindex_progress", Flat: true, Payload: map[string]any{"processed": 0, "total": totalGroups, "stage": "walking"}})
	scanned, added, skipped, errorsCount, processed := 0, 0, 0, 0, 0
	for _, folder := range groupDirs {
		groupID, groupName := groupIDs[folder], groupNames[folder]
		if groupID == "" {
			groupID, groupName = "unknown:"+folder, folder
		}
		groupRoot := filepath.Join(root, folder)
		_ = filepath.WalkDir(groupRoot, func(abs string, entry fs.DirEntry, err error) error {
			if err != nil {
				errorsCount++
				return nil
			}
			if abs != groupRoot && strings.HasPrefix(entry.Name(), ".") {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if !entry.Type().IsRegular() || strings.HasSuffix(entry.Name(), ".part") {
				return nil
			}
			rel, err := filepath.Rel(root, abs)
			if err != nil {
				errorsCount++
				return nil
			}
			a.ingestReindexFile(ctx, abs, rel, folder, groupID, groupName, &scanned, &added, &skipped, &errorsCount)
			return nil
		})
		processed++
		status["currentGroup"] = groupName
		progress := map[string]any{"added": added, "currentGroup": groupName, "errors": errorsCount, "groups": totalGroups, "processed": processed, "scanned": scanned, "skipped": skipped, "startedAt": started.UnixMilli(), "stage": "walking", "total": totalGroups}
		status["progress"] = progress
		a.hub.Broadcast(ws.Event{Type: "reindex_progress", Flat: true, Payload: progress})
	}
	finished := time.Now()
	result := map[string]any{"added": added, "errors": errorsCount, "finishedAt": finished.UnixMilli(), "groups": totalGroups, "scanned": scanned, "skipped": skipped, "startedAt": started.UnixMilli()}
	status["added"], status["errors"], status["groups"], status["processed"], status["scanned"], status["skipped"], status["total"] = added, errorsCount, totalGroups, processed, scanned, skipped, totalGroups
	status["running"], status["stage"], status["finishedAt"], status["durationMs"], status["successes"], status["currentGroup"], status["result"] = false, "done", finished.UnixMilli(), finished.Sub(started).Milliseconds(), previousSuccesses+1, lastGroupName(status), result
	status["progress"] = map[string]any{"added": added, "currentGroup": lastGroupName(status), "errors": errorsCount, "groups": totalGroups, "processed": processed, "scanned": scanned, "skipped": skipped, "startedAt": started.UnixMilli(), "total": totalGroups}
	a.maintenanceMu.Lock()
	a.reindexStatus = cloneConfigValue(status).(map[string]any)
	a.reindexLastRun = map[string]any{"added": added, "finishedAt": finished.UnixMilli(), "scanned": scanned}
	a.maintenanceMu.Unlock()
	// The disk walker emits its historical event, then the tracker emits the
	// normalized event consumed by the dashboard.
	a.hub.Broadcast(ws.Event{Type: "reindex_done", Flat: true, Payload: result})
	a.hub.Broadcast(ws.Event{Type: "reindex_done", Flat: true, Payload: map[string]any{"added": added, "durationMs": finished.Sub(started).Milliseconds(), "errors": errorsCount, "finishedAt": finished.UnixMilli(), "groups": totalGroups, "kind": "reindex", "scanned": scanned, "skipped": skipped, "startedAt": started.UnixMilli()}})
}

func lastGroupName(status map[string]any) string {
	if v, ok := status["currentGroup"].(string); ok {
		return v
	}
	return ""
}

func (a *App) ingestReindexFile(ctx context.Context, abs, rel, _ string, groupID, groupName string, scanned, added, skipped, errorsCount *int) {
	*scanned++
	st, err := os.Stat(abs)
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 {
		*skipped++
		return
	}
	// What is written beside the videos is not a file of a chat.
	var info bool
	if a.db.Reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tgdl_info_files WHERE location='' AND path=?)`, filepath.ToSlash(rel)).Scan(&info) == nil && info {
		*skipped++
		return
	}
	// A deleted file that could not be moved out of its folder stays deleted.
	var trashed bool
	if a.db.Reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tgdl_trash WHERE stored=?)`, filepath.ToSlash(rel)).Scan(&trashed) == nil && trashed {
		*skipped++
		return
	}
	rel = filepath.ToSlash(rel)
	name := filepath.Base(abs)
	messageID := reindexMessageID(rel, name)
	fileType := reindexFileType(rel)
	topicID, topicName := reindexTopic(rel)
	backslash := strings.ReplaceAll(rel, "/", "\\")
	paths := []any{rel, backslash, "data/downloads/" + rel, `data\downloads\` + backslash}
	// A path already catalogued may have a real message ID and an arbitrary
	// filename (e.g. an import). Fill missing topic data for the same chat,
	// without replacing Telegram metadata or creating a second catalog entry.
	if topicID > 0 {
		args := append([]any{topicID, nullIfEmpty(topicName), groupID, topicID}, paths...)
		_, err = a.db.Writer.ExecContext(ctx, `UPDATE downloads
			SET topic_id=?, topic_name=COALESCE(NULLIF(topic_name,''),?)
			WHERE group_id=? AND (COALESCE(topic_id,0)=0 OR topic_id=?)
			AND (COALESCE(topic_id,0)=0 OR COALESCE(topic_name,'')='')
			AND file_path IN (?,?,?,?)`, args...)
		if err != nil {
			*errorsCount++
			return
		}
	}
	var topic any
	if topicID > 0 {
		topic = topicID
	}
	args := append([]any{groupID, groupName, messageID, name, st.Size(), fileType, rel, topic, nullIfEmpty(topicName)}, paths...)
	result, err := a.db.Writer.ExecContext(ctx, `INSERT OR IGNORE INTO downloads(group_id,group_name,message_id,file_name,file_size,file_type,file_path,topic_id,topic_name,status)
		SELECT ?,?,?,?,?,?,?,?,?,'completed' WHERE NOT EXISTS (SELECT 1 FROM downloads WHERE file_path IN (?,?,?,?))`, args...)
	if err != nil {
		*errorsCount++
		return
	}
	changes, err := result.RowsAffected()
	if err != nil {
		*errorsCount++
	} else if changes > 0 {
		*added++
	} else {
		*skipped++
	}
}

func reindexMessageID(rel, name string) int64 {
	if match := reMessageID.FindStringSubmatch(name); len(match) == 2 {
		if n, err := strconv.ParseInt(match[1], 10, 64); err == nil {
			return n
		}
	}
	sum := sha256.Sum256([]byte(rel))
	n := int64(binary.BigEndian.Uint32(sum[:4]))
	if n == 0 {
		n = 1
	}
	return -n
}

// reindexTopic recognises both generated forum layouts, even if the
// current setting differs from the one used when the file was saved.
func reindexTopic(rel string) (int64, string) {
	parts := strings.Split(rel, "/")
	if len(parts) < 4 {
		return 0, ""
	}
	folder := parts[1]
	if reindexDirectoryType(parts[1]) != "" {
		folder = parts[2]
	} else if reindexDirectoryType(parts[2]) == "" {
		return 0, ""
	}
	match := reTopicFolder.FindStringSubmatch(folder)
	if len(match) != 3 {
		return 0, ""
	}
	id, err := strconv.ParseInt(match[2], 10, 64)
	if err != nil || id <= 0 {
		return 0, ""
	}
	if match[1] == "Topic" {
		return id, "" // fallback directory name when Telegram's name was unknown
	}
	return id, match[1]
}

func reindexDirectoryType(dir string) string {
	switch dir {
	case "images":
		return "photo"
	case "videos":
		return "video"
	case "audio":
		return "audio"
	case "stickers":
		return "sticker"
	case "gifs":
		return "gif"
	case "documents", "others":
		return "document"
	}
	return ""
}

func reindexFileType(rel string) string {
	parts := strings.Split(rel, "/")
	// The first components after the chat are the media type and optional
	// topic, followed by any filename-template directories.
	for i := 1; i < len(parts)-1 && i <= 2; i++ {
		dir := parts[i]
		if kind := reindexDirectoryType(dir); kind != "" {
			return kind
		}
	}
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".jpg", ".jpeg", ".png", ".webp", ".heic", ".heif", ".gif":
		return "photo"
	case ".mp4", ".mov", ".avi", ".mkv", ".webm":
		return "video"
	case ".mp3", ".ogg", ".wav", ".m4a", ".opus", ".flac":
		return "audio"
	}
	return "document"
}

func (a *App) handleDBVacuumStatus(w http.ResponseWriter, _ *http.Request) {
	a.maintenanceMu.Lock()
	v := cloneConfigValue(a.vacuumStatus)
	a.maintenanceMu.Unlock()
	writeJSON(w, http.StatusOK, v)
}

func (a *App) handleDBVacuum(w http.ResponseWriter, r *http.Request) {
	body, _ := readAuthBody(w, r)
	if body["confirm"] != true {
		writeJSONError(w, http.StatusBadRequest, `Pass {"confirm": true} in the request body to proceed.`)
		return
	}
	a.maintenanceMu.Lock()
	if a.vacuumStatus["running"] == true {
		a.maintenanceMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "A vacuum is already running", "code": "ALREADY_RUNNING"})
		return
	}
	attempts, _ := a.vacuumStatus["attempts"].(int)
	successes, _ := a.vacuumStatus["successes"].(int)
	status := maintenanceIdleStatus("dbVacuum")
	status["failures"] = a.vacuumStatus["failures"]
	started := time.Now()
	status["attempts"], status["running"], status["stage"], status["startedAt"] = attempts+1, true, "vacuuming", started.UnixMilli()
	a.vacuumStatus = cloneConfigValue(status).(map[string]any)
	a.maintenanceMu.Unlock()
	if !a.launchMaintenance(func() { a.runDBVacuum(status, started, successes) }) {
		writeJSONError(w, http.StatusServiceUnavailable, "server is stopping")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"started": true, "success": true})
}

func (a *App) runDBVacuum(status map[string]any, started time.Time, previousSuccesses int) {
	a.hub.Broadcast(ws.Event{Type: "db_vacuum_progress", Flat: true, Payload: map[string]any{"stage": "vacuuming"}})
	// Hold the sole writer connection across both measurements and VACUUM so
	// another application write cannot be included on only one side. SQLite
	// may still grow a small database while repacking its schema/B-trees.
	var beforePages, afterPages, pageSize int64
	conn, err := a.db.Writer.Conn(a.ctx)
	if err == nil {
		defer conn.Close()
		err = conn.QueryRowContext(a.ctx, "PRAGMA page_count").Scan(&beforePages)
		if err == nil {
			err = conn.QueryRowContext(a.ctx, "PRAGMA page_size").Scan(&pageSize)
		}
		if err == nil {
			_, err = conn.ExecContext(a.ctx, "VACUUM")
		}
		if err == nil {
			err = conn.QueryRowContext(a.ctx, "PRAGMA page_count").Scan(&afterPages)
		}
	}
	finished := time.Now()
	status["running"], status["finishedAt"], status["durationMs"] = false, finished.UnixMilli(), finished.Sub(started).Milliseconds()
	payload := map[string]any{"kind": "dbVacuum", "durationMs": finished.Sub(started).Milliseconds()}
	if err != nil {
		status["stage"], status["error"], status["result"], status["successes"] = "error", err.Error(), nil, previousSuccesses
		failures, _ := status["failures"].(int)
		status["failures"] = failures + 1
		payload["error"] = err.Error()
	} else {
		beforeBytes, afterBytes := beforePages*pageSize, afterPages*pageSize
		result := map[string]any{"beforeBytes": beforeBytes, "afterBytes": afterBytes, "reclaimedBytes": maxInt64(0, beforeBytes-afterBytes)}
		status["stage"], status["error"], status["successes"], status["result"] = "done", nil, previousSuccesses+1, result
		for k, v := range result {
			payload[k] = v
		}
	}
	a.maintenanceMu.Lock()
	a.vacuumStatus = cloneConfigValue(status).(map[string]any)
	a.maintenanceMu.Unlock()
	a.hub.Broadcast(ws.Event{Type: "db_vacuum_done", Flat: true, Payload: payload})
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
