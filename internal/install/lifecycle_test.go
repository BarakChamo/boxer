package install

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestAnOrchestratorsLifecycleFile(t *testing.T) {
	for name, l := range Lifecycles {
		root := t.TempDir()
		r, err := Lifecycle(root, name)
		if err != nil || len(r.Written) != 1 || LifecycleStatus(root, name) != "installed" {
			t.Fatal(name, r, err)
		}
		b, _ := os.ReadFile(r.Written[0])
		var v map[string]any
		if strings.HasSuffix(l.file, ".json") {
			err = json.Unmarshal(b, &v)
		} else {
			_, err = toml.Decode(string(b), &v)
		}
		if err != nil || v["setup"] == nil {
			t.Error(name, v, err)
		}
		if r, err := Lifecycle(root, name); err != nil || len(r.Written) != 0 {
			t.Error(name, "a second install", r, err)
		}
		if _, err := UninstallLifecycle(root, name); err != nil || LifecycleStatus(root, name) != "no" {
			t.Error(name, err)
		}
		if ents, _ := os.ReadDir(root); len(ents) > 0 {
			t.Error(name, "left", ents)
		}
		// Someone's own file is not touched, either way.
		mine := filepath.Join(root, l.dir, l.file)
		_ = os.MkdirAll(filepath.Dir(mine), 0o755)
		_ = os.WriteFile(mine, []byte("mine"), 0o644)
		if _, err := Lifecycle(root, name); err == nil || !strings.Contains(err.Error(), "fix: add `boxer up`") {
			t.Error(name, err)
		}
		_, _ = UninstallLifecycle(root, name)
		if b, _ := os.ReadFile(mine); string(b) != "mine" {
			t.Errorf("%s: %q", name, b)
		}
	}
	root := t.TempDir()
	_ = os.Mkdir(filepath.Join(root, ".superset"), 0o755)
	if r, err := Lifecycle(root, "paradev"); err != nil || !strings.Contains(r.Written[0], ".superset") {
		t.Error("the older folder", r, err)
	}
}
