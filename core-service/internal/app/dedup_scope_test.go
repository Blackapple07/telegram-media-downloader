package app

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScopedCopies(t *testing.T) {
	a, err := newConfiguredTestApp(t.Context(), Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for i, g := range []string{"a", "a", "a", "b", "b"} {
		name := string(rune('a'+i)) + ".mp4"
		if err := os.WriteFile(filepath.Join(a.downloadsDir, name), []byte("abc"), 0600); err != nil {
			t.Fatal(err)
		}
		_, err = a.db.Writer.Exec(`INSERT INTO downloads(id,group_id,message_id,file_type,file_name,file_path,file_size,file_hash,topic_id) VALUES(?,?,?,'video',?,?,3,?,?)`, i+1, g, i+1, name, name, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", i/2)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		query       string
		sets, count int
	}{
		{"scope=global", 1, 5}, {"scope=group", 2, 5}, {"scope=topic", 1, 2}, {"scope=group&groupId=a&kind=video", 1, 3}, {"scope=global&groupId=a&groupId=b", 1, 5}, {"scope=group&kind=photo", 0, 0},
	} {
		s, e := readDedupScope(httptest.NewRequest("GET", "/?"+tc.query, nil))
		if e != nil {
			t.Fatal(e)
		}
		sets, e := a.loadDedupSets(t.Context(), s)
		n := 0
		for _, set := range sets {
			n += set["count"].(int)
		}
		if e != nil || len(sets) != tc.sets || n != tc.count {
			t.Fatalf("%s: %v %v", tc.query, sets, e)
		}
	}
	base := "/api/maintenance/dedup/"
	for _, body := range []string{`{"ids":[4]}`, `{"ids":[1,2,3]}`} {
		w := accountRequest(t, a, "POST", base+"delete?scope=group&groupId=a", body)
		if w.Code != 409 {
			t.Fatal(w.Code, w.Body)
		}
	}
	dir := t.TempDir()
	for name, body := range map[string]string{"copy.mp4": "abc", "a.mp4": "def", "other.mp4": "abcd"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	post := func(folder string, picks map[string]string) (map[string]externalMatch, string) {
		b, _ := json.Marshal(map[string]any{"folder": folder, "picks": picks})
		w := accountRequest(t, a, "POST", base+"external?scope=group&groupId=a", string(b))
		var res struct {
			Files []externalMatch
			Batch string
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		m := map[string]externalMatch{}
		for _, f := range res.Files {
			m[f.Path] = f
		}
		return m, res.Batch
	}
	files, _ := post(dir, nil)
	if files["copy.mp4"].State != "same" || files["a.mp4"].State != "different" || files["other.mp4"].State != "only" {
		t.Fatal(files)
	}
	picks := map[string]string{"copy.mp4": files["copy.mp4"].Hash}
	cp := filepath.Join(dir, "copy.mp4")
	if err := os.WriteFile(cp, []byte("xyz"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, batch := post(dir, picks); batch != "" {
		t.Fatal(batch)
	}
	if err := os.WriteFile(cp, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	files, batch := post(dir, picks)
	data, e := os.ReadFile(filepath.Join(dir, batch, "copy.mp4"))
	if !strings.HasPrefix(batch, ".tgdl-duplicates-") || files["copy.mp4"].State != "moved" || e != nil || string(data) != "abc" {
		t.Fatal(files, e)
	}
	b, _ := json.Marshal(map[string]string{"folder": a.downloadsDir})
	if w := accountRequest(t, a, "POST", base+"external?scope=group", string(b)); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if w := accountRequest(t, a, "POST", base+"delete?scope=group&groupId=a", `{"ids":[1]}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	var left int
	if e := a.db.Reader.QueryRow("SELECT COUNT(*) FROM downloads WHERE group_id='b'").Scan(&left); e != nil || left != 2 {
		t.Fatal(left, e)
	}
}
