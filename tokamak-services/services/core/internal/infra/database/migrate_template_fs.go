package database

import (
	"bytes"
	"io"
	"io/fs"
	"strings"
	"time"
)

// SchemaTemplateFS wraps an io/fs.FS containing SQL migration files and
// replaces the literal "{{SCHEMA}}" with the configured schema identifier
// at read time. The migration runner sees post-substitution bytes and is
// unaware that the underlying files are templated.
//
// The schema field must already be validated against pgIdentRE — this type
// performs no quoting of its own. Substitution happens only when reading
// regular files; directory listings pass through unchanged.
type SchemaTemplateFS struct {
	Base   fs.FS
	Schema string
}

func (s SchemaTemplateFS) Open(name string) (fs.File, error) {
	f, err := s.Base.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if info.IsDir() {
		return f, nil
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	rendered := []byte(strings.ReplaceAll(string(raw), "{{SCHEMA}}", s.Schema))
	return &memoryFile{
		name:    info.Name(),
		size:    int64(len(rendered)),
		mode:    info.Mode(),
		modTime: info.ModTime(),
		body:    bytes.NewReader(rendered),
	}, nil
}

func (s SchemaTemplateFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if rd, ok := s.Base.(fs.ReadDirFS); ok {
		return rd.ReadDir(name)
	}
	f, err := s.Base.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if dir, ok := f.(fs.ReadDirFile); ok {
		return dir.ReadDir(-1)
	}
	return nil, fs.ErrInvalid
}

type memoryFile struct {
	name    string
	size    int64
	mode    fs.FileMode
	modTime time.Time
	body    *bytes.Reader
}

func (m *memoryFile) Stat() (fs.FileInfo, error)                { return memoryFileInfo{m: m}, nil }
func (m *memoryFile) Read(p []byte) (int, error)                { return m.body.Read(p) }
func (m *memoryFile) Close() error                              { return nil }
func (m *memoryFile) Seek(off int64, whence int) (int64, error) { return m.body.Seek(off, whence) }

type memoryFileInfo struct{ m *memoryFile }

func (i memoryFileInfo) Name() string       { return i.m.name }
func (i memoryFileInfo) Size() int64        { return i.m.size }
func (i memoryFileInfo) Mode() fs.FileMode  { return i.m.mode }
func (i memoryFileInfo) IsDir() bool        { return false }
func (i memoryFileInfo) Sys() any           { return nil }
func (i memoryFileInfo) ModTime() time.Time { return i.m.modTime }
