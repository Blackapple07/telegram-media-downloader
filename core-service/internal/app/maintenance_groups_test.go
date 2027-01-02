package app

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMaintenanceGroupSelection(t *testing.T) {
	ctx := t.Context()
	a, err := newConfiguredTestApp(ctx, Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for _, id := range []string{"a", "b", "c"} {
		dir := filepath.Join(a.downloadsDir, id, "videos")
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "new.mp4"), []byte("new"), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := a.db.Writer.Exec(`INSERT INTO downloads(group_id,message_id,file_name,file_path,file_type) VALUES(?,1,'gone.mp4',?,'video')`, id, id+"/videos/gone.mp4")
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, url := range []string{"/?selected=1", "/?groupId=", "/?groupId=%ZZ"} {
		if _, err := maintenanceGroups(httptest.NewRequest("POST", url, nil)); err == nil {
			t.Fatal(url)
		}
	}
	ids, err := maintenanceGroups(httptest.NewRequest("POST", "/?selected=1&groupId=a&groupId=b", nil))
	if err != nil || len(ids) != 2 {
		t.Fatal(ids, err)
	}
	roots, err := a.selectedRoots(ctx, ids)
	if err != nil || len(roots) != 2 {
		t.Fatal(roots, err)
	}
	if one, err := a.selectedRoots(ctx, []string{"c"}); err != nil || len(one) != 1 {
		t.Fatal(one, err)
	}
	a.runReindexScoped(ctx, maintenanceIdleStatus("reindex"), time.Now(), 0, roots)
	if n := rowCount(t, a, "file_name='new.mp4' AND group_id IN ('a','b')"); n != 2 {
		t.Fatal(n)
	}
	if n := rowCount(t, a, "file_name='new.mp4' AND group_id='c'"); n != 0 {
		t.Fatal(n)
	}
	res, err := a.sweepIntegrity(ctx, false, nil, ids...)
	if err != nil || res.Scanned != 4 || res.Pruned != 2 {
		t.Fatal(res, err)
	}
	if n := rowCount(t, a, "file_name='gone.mp4' AND group_id='c'"); n != 1 {
		t.Fatal(n)
	}
	if _, err := a.db.Writer.Exec(`INSERT INTO downloads(group_id,message_id,file_path) VALUES('other',1,'a/shared.mp4')`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.selectedRoots(ctx, []string{"a"}); err == nil {
		t.Fatal("ambiguous folder accepted")
	}
}
