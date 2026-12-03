//go:build unix

package launcher

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestASymlinkedSecretsDirectoryIsRefused(t *testing.T) {
	base := t.TempDir()
	data := filepath.Join(base, "data")
	docs := filepath.Join(base, "docs") // a served tree
	for _, d := range []string{data, docs} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(docs, filepath.Join(data, "secrets")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(data, "secrets", "lite.env")
	if _, err := loadSecretsFresh(path, env(nil)); err == nil || !strings.Contains(err.Error(), "outside the data directory") {
		t.Fatalf("symlinked secrets directory: %v", err)
	}
	if entries, _ := os.ReadDir(docs); len(entries) != 0 {
		t.Fatalf("nothing may be written through the symlink: %v", entries)
	}

	// lite.env itself as a symlink out of the data directory.
	data2 := filepath.Join(base, "data2")
	if err := os.MkdirAll(filepath.Join(data2, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(docs, "lite.env"), filepath.Join(data2, "secrets", "lite.env")); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSecretsFresh(filepath.Join(data2, "secrets", "lite.env"), env(nil)); err == nil || !strings.Contains(err.Error(), "is a symlink") {
		t.Fatalf("symlinked lite.env: %v", err)
	}

	// A symlinked data directory is fine: the comparison is against its target.
	realData := filepath.Join(base, "real-data")
	if err := os.MkdirAll(realData, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "data-link")
	if err := os.Symlink(realData, link); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSecretsFresh(filepath.Join(link, "secrets", "lite.env"), env(nil)); err != nil {
		t.Fatalf("symlinked data directory: %v", err)
	}
}

func TestReadSecretsAppliesThePlacementRules(t *testing.T) {
	base := t.TempDir()
	// An initialized install, then its secrets directory swapped for a
	// symlink into a served tree holding a copy.
	data := filepath.Join(base, "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(data, "secrets", "lite.env")
	if _, err := loadSecretsFresh(path, env(nil)); err != nil {
		t.Fatal(err)
	}
	docs := filepath.Join(base, "docs")
	if err := os.Rename(filepath.Join(data, "secrets"), docs); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(docs, filepath.Join(data, "secrets")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSecrets(path, env(nil)); err == nil || !strings.Contains(err.Error(), "outside the data directory") {
		t.Fatalf("user command through a symlinked secrets directory: %v", err)
	}
	// lite.env itself a symlink (to a file inside the data directory, even).
	data2 := filepath.Join(base, "data2")
	if err := os.MkdirAll(data2, 0o700); err != nil {
		t.Fatal(err)
	}
	path2 := filepath.Join(data2, "secrets", "lite.env")
	if _, err := loadSecretsFresh(path2, env(nil)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path2, filepath.Join(data2, "secrets", "real.env")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.env", path2); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSecrets(path2, env(nil)); err == nil || !strings.Contains(err.Error(), "is a symlink") {
		t.Fatalf("user command through a symlinked lite.env: %v", err)
	}
}

func TestAnExposedSecretsFileIsRefused(t *testing.T) {
	data := t.TempDir()
	path := filepath.Join(data, "secrets", "lite.env")
	if _, err := loadSecretsFresh(path, env(nil)); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []os.FileMode{0o640, 0o604, 0o660} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := loadSecretsFresh(path, env(nil)); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("startup with mode %04o: %v", mode, err)
		}
		if _, err := ReadSecrets(path, env(nil)); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("user command with mode %04o: %v", mode, err)
		}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSecrets(path, env(nil)); err != nil {
		t.Fatalf("mode 0600: %v", err)
	}
}
