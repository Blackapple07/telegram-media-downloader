package app

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReindexTopicFolders(t *testing.T) {
	a, _ := archiveTestApp(t, false)
	ctx := t.Context()
	cfg, err := a.config.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	configuredGroups(cfg)[archiveGroup]["name"] = "Archive/chat"
	if err := a.config.Save(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	const group = "Archive_chat/"
	fixtures := []struct {
		file, kind, topicName string
		topicID, messageID    int64
	}{
		{"General (1)/videos/clip_101_0123456789abcdef0123456789abcdef.mp4", "video", "General", 1, 101},
		{"Cats (5)/images/2026/picture_102.jpg", "photo", "Cats", 5, 102},
		{"videos/Cats (6)/clip_103.mp4", "video", "Cats", 6, 103},
		{"documents/Topic (8)/report_104.pdf", "document", "", 8, 104},
		{"gifs/Animation (9)/clip_105.mp4", "gif", "Animation", 9, 105},
		{"Sticker (10)/stickers/sticker_106.webp", "sticker", "Sticker", 10, 106},
		{"images/photo_107.jpg", "photo", "", 0, 107},
		{"audio/Live (11)/my track.mp3", "audio", "Live", 11, 0},
		{"videos/2026/clip_109.mp4", "video", "", 0, 109},
	}
	for _, f := range fixtures {
		writeImportFile(t, a.downloadsDir, group+f.file, "file contents")
	}
	for _, f := range []string{"Cats (5)/images/.hidden.jpg", "Cats (5)/images/.temp/ignored.jpg", "Cats (5)/images/unfinished.jpg.part"} {
		writeImportFile(t, a.downloadsDir, group+f, "ignored")
	}
	outside := t.TempDir()
	writeImportFile(t, outside, "external_170.jpg", "external")
	// The walker must not follow symlinks into another directory.
	if err := os.Symlink(outside, filepath.Join(a.downloadsDir, group, "linked")); err != nil && !os.IsPermission(err) {
		t.Fatal(err)
	}
	// An imported file with a real message ID but arbitrary filename and
	// missing topic metadata must be updated by path, without duplication.
	const imported = group + "Cats (5)/videos/imported.mp4"
	writeImportFile(t, a.downloadsDir, imported, "imported")
	if _, err := a.db.Writer.ExecContext(ctx, `INSERT INTO downloads(group_id,message_id,file_name,file_path,file_type,status,telegram_media_id) VALUES(?,200,'imported.mp4',?,'video','completed','1234')`, archiveGroup, imported); err != nil {
		t.Fatal(err)
	}
	// Telegram metadata is authoritative even when an old folder name differs.
	const existing = group + "videos/Cats (6)/existing.mp4"
	writeImportFile(t, a.downloadsDir, existing, "existing")
	if _, err := a.db.Writer.ExecContext(ctx, `INSERT INTO downloads(group_id,message_id,file_name,file_path,file_type,status,topic_id,topic_name) VALUES(?,201,'existing.mp4',?,'video','completed',6,'Renamed')`, archiveGroup, existing); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 2; pass++ {
		status := maintenanceIdleStatus("reindex")
		a.runReindex(ctx, status, time.Now(), 0)
		if jobCount(status["errors"]) != 0 || status["stage"] != "done" {
			t.Fatalf("reindex: %v", status)
		}
		wantAdded := 0
		if pass == 0 {
			wantAdded = len(fixtures)
		}
		if got := jobCount(status["added"]); got != wantAdded {
			t.Fatalf("pass %d: added %d want %d", pass, got, wantAdded)
		}
	}
	for _, f := range fixtures {
		var groupID, kind string
		var topicName sql.NullString
		var topicID, messageID int64
		if err := a.db.Reader.QueryRowContext(ctx, `SELECT group_id,file_type,COALESCE(topic_id,0),topic_name,message_id FROM downloads WHERE file_path=?`, group+f.file).Scan(&groupID, &kind, &topicID, &topicName, &messageID); err != nil {
			t.Fatalf("%s: %v", f.file, err)
		}
		if groupID != archiveGroup || kind != f.kind || topicID != f.topicID || topicName.String != f.topicName || (f.messageID != 0 && messageID != f.messageID) || (f.messageID == 0 && messageID >= 0) {
			t.Fatalf("%s recovered: %s %s %d %q %d", f.file, groupID, kind, topicID, topicName.String, messageID)
		}
	}
	var id int64
	var name, identity string
	if err := a.db.Reader.QueryRowContext(ctx, `SELECT topic_id,topic_name,telegram_media_id FROM downloads WHERE group_id=? AND message_id=200`, archiveGroup).Scan(&id, &name, &identity); err != nil || id != 5 || name != "Cats" || identity != "1234" {
		t.Fatalf("imported metadata %d %q %q %v", id, name, identity, err)
	}
	if err := a.db.Reader.QueryRowContext(ctx, `SELECT topic_name FROM downloads WHERE group_id=? AND message_id=201`, archiveGroup).Scan(&name); err != nil || name != "Renamed" {
		t.Fatalf("authoritative name %q %v", name, err)
	}
	var count int
	if err := a.db.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM downloads`).Scan(&count); err != nil || count != len(fixtures)+2 {
		t.Fatalf("catalog count %d %v", count, err)
	}
	if got := a.existingTopicFolder(ctx, archiveGroup, 6); !strings.HasSuffix(got, " (6)") {
		t.Fatalf("topic folder reuse: %q", got)
	}
}
