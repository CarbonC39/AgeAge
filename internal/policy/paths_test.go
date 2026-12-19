package policy

import (
	"path/filepath"
	"testing"
)

func TestInstancePathBoundaries(t *testing.T) {
	cfg := testConfig(t)
	cfg.ProtectedPaths = []string{filepath.Join(cfg.WorkDir, "data", "ageage.db"), filepath.Join(cfg.WorkDir, "run")}
	d := dispatcher(t, cfg, testTool{name: "file_read", meta: ToolMeta{ReadOnly: true}})
	for _, path := range []string{"data/ageage.db", "run/daemon.sock", "config/master.key", "config/credentials.toml", "work/.GiT/HEAD"} {
		_, err := d.Dispatch(t.Context(), dispatchRequest("file_read", `{"path":"`+path+`"}`))
		envelope(t, err, PermissionDenied)
	}
	for _, path := range []string{"work/ageage.db", "work/daemon.sock", "work/master.key", "work/credentials.toml", "work/instance.lock/file"} {
		if _, err := d.Dispatch(t.Context(), dispatchRequest("file_read", `{"path":"`+path+`"}`)); err != nil {
			t.Errorf("read %q: %v", path, err)
		}
	}
}
