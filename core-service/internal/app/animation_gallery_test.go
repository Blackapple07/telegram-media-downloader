package app

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func TestAnimationGallery(t *testing.T) {
	ctx := t.Context()
	a, err := newConfiguredTestApp(ctx, Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	_, err = a.db.Writer.Exec(`INSERT INTO downloads(id,group_id,message_id,file_type,file_name,file_path,file_size) VALUES
 (1,'123',1,'gif','loop.MP4','chat/gifs/loop.MP4',1),
 (2,'123',2,'gif','loop.gif','chat/gifs/loop.gif',2),
 (3,'123',3,'video','clip.mp4','chat/videos/clip.mp4',3),
 (4,'123',4,'gif','unknown.bin','chat/gifs/unknown.bin',4)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		bucket, search string
		want           int
	}{
		{"", "", 4}, {"videos", "", 2}, {"images", "", 1}, {"videos", "loop", 1}, {"images", "loop", 1},
	} {
		req := httptest.NewRequest("GET", "/api/downloads/all", nil)
		files, total, err := a.queryGalleryFiles(req, galleryQuery{groupID: "123", typeName: tc.bucket, search: tc.search, limit: 10})
		if err != nil || total != int64(tc.want) || len(files) != tc.want {
			t.Fatalf("%+v: %v %d %v", tc, err, total, files)
		}
		for _, f := range files {
			if tc.bucket != "" && f["type"] != tc.bucket {
				t.Fatalf("wrong bucket: %v", f)
			}
			if f["name"] == "loop.MP4" && (f["type"] != "videos" || f["fullPath"] != "chat/gifs/loop.MP4") {
				t.Fatalf("animation: %v", f)
			}
		}
	}
	w := accountRequest(t, a, "GET", "/api/groups/123/stats", "")
	var stats struct{ ByType map[string]int }
	if json.Unmarshal(w.Body.Bytes(), &stats) != nil || stats.ByType["video"] != 2 || stats.ByType["photo"] != 1 || stats.ByType["gif"] != 1 {
		t.Fatalf("stats: %s", w.Body)
	}
	for kind, n := range map[string]int{"video": 2, "image": 1, "all": 3} {
		rows, err := a.thumbRows(ctx, kind)
		if err != nil || len(rows) != n {
			t.Fatalf("thumbs %s: %v %v", kind, rows, err)
		}
	}
	if _, _, videos, err := a.seekbarCounts(ctx); err != nil || videos != 2 {
		t.Fatalf("videos %d: %v", videos, err)
	}
	var n int
	if err := a.db.Reader.QueryRow("SELECT count(*) FROM downloads WHERE file_type='gif'").Scan(&n); err != nil || n != 3 {
		t.Fatalf("stored animations %d: %v", n, err)
	}
}

func TestAnimationPreviews(t *testing.T) {
	a := seekbarTestApp(t)
	seekbarVideo(t, a, 1, "chat/gifs/loop.mp4", true)
	if _, err := a.db.Writer.Exec("UPDATE downloads SET file_type='gif' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	w := accountRequest(t, a, "GET", "/api/thumbs/1?w=320", "")
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/webp" {
		t.Fatalf("thumb %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	out, err := a.seekbarScan(t.Context(), "", func(map[string]any) {})
	if err != nil || out["generated"] != 1 {
		t.Fatalf("seekbar %v: %v", out, err)
	}
}
