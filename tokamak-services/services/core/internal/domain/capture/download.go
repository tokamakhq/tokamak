package capture

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// ErrPresignUnsupported is a store's answer to Presign when it has no URL a
// browser could fetch (local-disk storage on a single-host deployment). The
// export and record reads then mark their links Served, and the HTTP layer
// streams the object through its own authenticated routes instead.
var ErrPresignUnsupported = errors.New("capture: presigned URLs are not supported by this store")

// ErrStorageIntegrity is a served download refused because the stored object
// no longer matches what the export recorded (a file truncated or replaced
// on disk). Nothing is sent: a short file must not pass for a complete one.
var ErrStorageIntegrity = errors.New("capture: stored object does not match its recorded size")

// Download is a served object: Body streams it (the caller closes it) and
// Size is its length, or -1 when unknown.
type Download struct {
	Body io.ReadCloser
	Size int64
}

// ExportFileDownload opens one file of a finished export in the
// organization. Only a name the export itself lists is served, and only from
// a store that cannot presign; anything else, and an export that is not
// done, is not found.
func (s *Service) ExportFileDownload(ctx context.Context, orgID uint, id, name string) (ExportFile, Download, error) {
	br, err := s.browse()
	if err != nil {
		return ExportFile{}, Download{}, err
	}
	e, err := br.Export(ctx, orgID, id)
	if err != nil {
		return ExportFile{}, Download{}, err
	}
	return s.exportFile(ctx, orgID, e, name)
}

// SelfExportFileDownload is ExportFileDownload for one of the caller's own
// exports, under SelfExportWithLinks' checks: another member's or an
// administrator's export is not found.
func (s *Service) SelfExportFileDownload(ctx context.Context, orgID, userID uint, id, name string) (ExportFile, Download, error) {
	e, err := s.selfExport(ctx, orgID, userID, id)
	if err != nil {
		return ExportFile{}, Download{}, err
	}
	return s.exportFile(ctx, orgID, e, name)
}

func (s *Service) exportFile(ctx context.Context, orgID uint, e Export, name string) (ExportFile, Download, error) {
	if e.State != "done" {
		return ExportFile{}, Download{}, ErrNotFound
	}
	for _, f := range e.Files {
		if f.Name != name || f.Key == "" {
			continue
		}
		store, err := s.StoreFor(ctx, orgID, e.StorageProvider)
		if err != nil {
			return ExportFile{}, Download{}, err
		}
		d, err := openServed(ctx, store, f.Key)
		if err != nil {
			return ExportFile{}, Download{}, err
		}
		// The export recorded each file's length when it wrote it; a store
		// that reports a different length now holds a damaged file.
		if f.Bytes > 0 && d.Size >= 0 && d.Size != f.Bytes {
			_ = d.Body.Close()
			return ExportFile{}, Download{}, fmt.Errorf("%w: %s is %d bytes, export recorded %d", ErrStorageIntegrity, f.Name, d.Size, f.Bytes)
		}
		return f, d, nil
	}
	return ExportFile{}, Download{}, ErrNotFound
}

// RecordRawDownload opens one record's stored object, decompressed: the JSON
// a presigned raw link would have served (as .json.gz). Like the export
// files, only a store that cannot presign is served.
func (s *Service) RecordRawDownload(ctx context.Context, orgID uint, executionID string) (Download, error) {
	br, err := s.browse()
	if err != nil {
		return Download{}, err
	}
	row, err := br.Record(ctx, orgID, executionID)
	if err != nil {
		return Download{}, err
	}
	store, err := s.StoreFor(ctx, orgID, row.StorageProvider)
	if err != nil {
		return Download{}, err
	}
	d, err := openServed(ctx, store, row.ObjectKey)
	if err != nil {
		return Download{}, err
	}
	return gunzipDownload(d)
}

// servedProbeTTL is the lifetime of the presign probe below; the URL is
// discarded.
const servedProbeTTL = time.Minute

// openServed opens key for a served download. A store that can presign is
// refused as not found: its links point at the bucket, never at core, so a
// direct request to the served route must not make core proxy the object.
func openServed(ctx context.Context, store ObjectStore, key string) (Download, error) {
	if _, err := store.Presign(ctx, key, servedProbeTTL); err == nil {
		return Download{}, ErrNotFound
	} else if !errors.Is(err, ErrPresignUnsupported) {
		return Download{}, err
	}
	if o, ok := store.(ObjectOpener); ok {
		body, size, err := o.Open(ctx, key)
		if err != nil {
			return Download{}, err
		}
		return Download{Body: body, Size: size}, nil
	}
	b, err := store.Get(ctx, key)
	if err != nil {
		return Download{}, err
	}
	return Download{Body: io.NopCloser(bytes.NewReader(b)), Size: int64(len(b))}, nil
}

// gunzipDownload decompresses d as it streams. Records are always stored as
// gzip JSON, so an object without a valid gzip header (empty, one byte,
// truncated inside the header, or not gzip at all) is a damaged object:
// refused with ErrStorageIntegrity before anything is sent, never served as
// if it were the JSON itself.
func gunzipDownload(d Download) (Download, error) {
	br := bufio.NewReader(d.Body)
	magic, err := br.Peek(2)
	if err != nil || !IsGzip(magic) {
		_ = d.Body.Close()
		return Download{}, fmt.Errorf("%w: record object is not gzip", ErrStorageIntegrity)
	}
	zr, err := gzip.NewReader(br) // reads and checks the whole header
	if err != nil {
		_ = d.Body.Close()
		return Download{}, fmt.Errorf("%w: record gzip header: %v", ErrStorageIntegrity, err)
	}
	return Download{Body: readCloser{Reader: zr, close: func() error {
		zerr := zr.Close()
		if err := d.Body.Close(); err != nil {
			return err
		}
		return zerr
	}}, Size: -1}, nil
}

type readCloser struct {
	io.Reader
	close func() error
}

func (r readCloser) Close() error { return r.close() }
