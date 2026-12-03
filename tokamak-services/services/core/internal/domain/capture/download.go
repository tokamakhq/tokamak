package capture

import (
	"context"
	"errors"
)

// ErrPresignUnsupported is a store's answer to Presign when it has no URL a
// browser could fetch (local-disk storage on a single-host deployment). The
// export and record reads then mark their links Served, and the HTTP layer
// streams the object through its own authenticated routes instead.
var ErrPresignUnsupported = errors.New("capture: presigned URLs are not supported by this store")

// ExportFileBody reads one file of a finished export in the organization.
// Only a name the export itself lists is served; anything else, and an
// export that is not done, is not found.
func (s *Service) ExportFileBody(ctx context.Context, orgID uint, id, name string) (ExportFile, []byte, error) {
	br, err := s.browse()
	if err != nil {
		return ExportFile{}, nil, err
	}
	e, err := br.Export(ctx, orgID, id)
	if err != nil {
		return ExportFile{}, nil, err
	}
	return s.exportFile(ctx, orgID, e, name)
}

// SelfExportFileBody is ExportFileBody for one of the caller's own exports,
// under SelfExportWithLinks' checks: another member's or an administrator's
// export is not found.
func (s *Service) SelfExportFileBody(ctx context.Context, orgID, userID uint, id, name string) (ExportFile, []byte, error) {
	e, err := s.selfExport(ctx, orgID, userID, id)
	if err != nil {
		return ExportFile{}, nil, err
	}
	return s.exportFile(ctx, orgID, e, name)
}

func (s *Service) exportFile(ctx context.Context, orgID uint, e Export, name string) (ExportFile, []byte, error) {
	if e.State != "done" {
		return ExportFile{}, nil, ErrNotFound
	}
	for _, f := range e.Files {
		if f.Name != name || f.Key == "" {
			continue
		}
		store, err := s.StoreFor(ctx, orgID, e.StorageProvider)
		if err != nil {
			return ExportFile{}, nil, err
		}
		body, err := store.Get(ctx, f.Key)
		if err != nil {
			return ExportFile{}, nil, err
		}
		return f, body, nil
	}
	return ExportFile{}, nil, ErrNotFound
}

// RecordRaw reads one record's stored object, decompressed: the JSON a
// presigned raw link would have served (as .json.gz).
func (s *Service) RecordRaw(ctx context.Context, orgID uint, executionID string) ([]byte, error) {
	br, err := s.browse()
	if err != nil {
		return nil, err
	}
	row, err := br.Record(ctx, orgID, executionID)
	if err != nil {
		return nil, err
	}
	store, err := s.StoreFor(ctx, orgID, row.StorageProvider)
	if err != nil {
		return nil, err
	}
	gz, err := store.Get(ctx, row.ObjectKey)
	if err != nil {
		return nil, err
	}
	return Gunzip(gz)
}
