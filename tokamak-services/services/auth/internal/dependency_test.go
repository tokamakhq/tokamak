package internal_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAuthDoesNotImportCore(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime caller unavailable")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(file), ".."))
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		forbidden := `"` + "tokamak/" + "core"
		if strings.Contains(string(body), forbidden) {
			t.Fatalf("auth package has forbidden Core service import: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
