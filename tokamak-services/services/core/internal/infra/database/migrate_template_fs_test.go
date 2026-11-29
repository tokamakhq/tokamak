package database

import (
	"io"
	"io/fs"
	"sort"
	"testing"
	"testing/fstest"
)

func TestSchemaTemplateFS_FileSubstitution(t *testing.T) {
	base := fstest.MapFS{
		"000001_init.up.sql": &fstest.MapFile{
			Data: []byte("CREATE SCHEMA IF NOT EXISTS {{SCHEMA}};\nCREATE TABLE {{SCHEMA}}.users (id bigserial);"),
		},
		"000002_noop.up.sql": &fstest.MapFile{
			Data: []byte("-- plain SQL, no template"),
		},
	}

	fsys := SchemaTemplateFS{Base: base, Schema: "tokamak_core"}

	t.Run("substitutes {{SCHEMA}} in file contents", func(t *testing.T) {
		f, err := fsys.Open("000001_init.up.sql")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer f.Close()
		got, err := io.ReadAll(f)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		want := "CREATE SCHEMA IF NOT EXISTS tokamak_core;\nCREATE TABLE tokamak_core.users (id bigserial);"
		if string(got) != want {
			t.Fatalf("got %q\nwant %q", got, want)
		}
	})

	t.Run("file without {{SCHEMA}} passes through unchanged", func(t *testing.T) {
		f, err := fsys.Open("000002_noop.up.sql")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer f.Close()
		got, err := io.ReadAll(f)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if string(got) != "-- plain SQL, no template" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("Stat returns post-substitution size", func(t *testing.T) {
		f, err := fsys.Open("000001_init.up.sql")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		want := int64(len("CREATE SCHEMA IF NOT EXISTS tokamak_core;\nCREATE TABLE tokamak_core.users (id bigserial);"))
		if info.Size() != want {
			t.Fatalf("Stat.Size() = %d, want %d", info.Size(), want)
		}
		if info.IsDir() {
			t.Fatal("Stat.IsDir() = true, want false")
		}
	})

	t.Run("missing file surfaces underlying error", func(t *testing.T) {
		_, err := fsys.Open("does_not_exist.sql")
		if err == nil {
			t.Fatal("expected error for missing file")
		}
	})
}

func TestSchemaTemplateFS_DirectoryPassthrough(t *testing.T) {
	base := fstest.MapFS{
		"sub/file.sql": &fstest.MapFile{Data: []byte("SELECT 1;")},
	}
	fsys := SchemaTemplateFS{Base: base, Schema: "llm_api"}

	d, err := fsys.Open("sub")
	if err != nil {
		t.Fatalf("Open dir: %v", err)
	}
	defer d.Close()
	info, err := d.Stat()
	if err != nil {
		t.Fatalf("Stat dir: %v", err)
	}
	if !info.IsDir() {
		t.Fatal("expected IsDir() true for directory")
	}
}

func TestSchemaTemplateFS_ReadDir(t *testing.T) {
	base := fstest.MapFS{
		"000001_init.up.sql": &fstest.MapFile{Data: []byte("{{SCHEMA}}")},
		"000002_two.up.sql":  &fstest.MapFile{Data: []byte("{{SCHEMA}}")},
		"README":             &fstest.MapFile{Data: []byte("note")},
	}
	fsys := SchemaTemplateFS{Base: base, Schema: "llm_api"}

	entries, err := fsys.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	want := []string{"000001_init.up.sql", "000002_two.up.sql", "README"}
	if len(names) != len(want) {
		t.Fatalf("got %v, want %v", names, want)
	}
	for i, n := range want {
		if names[i] != n {
			t.Fatalf("entry %d: got %q, want %q", i, names[i], n)
		}
	}
}

func TestSchemaTemplateFS_ImplementsFSReadDirFS(t *testing.T) {
	var _ fs.FS = SchemaTemplateFS{}
	var _ fs.ReadDirFS = SchemaTemplateFS{}
}
