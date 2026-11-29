package usagejournal

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"tokamak/core/internal/domain/usagetracking"
)

// Journal stores no prompts, responses or credentials. Its directory must be
// on persistent storage owned by this replica; files are private (0600).
type Journal struct {
	dir, after string
	mu         sync.Mutex
}

func New(dir string) (*Journal, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	// Verify the actual durability operations under the runtime UID, including
	// existing mounts whose ownership MkdirAll cannot validate.
	probe, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return nil, fmt.Errorf("usage journal is not writable: %w", err)
	}
	name := probe.Name()
	defer os.Remove(name)
	_, writeErr := probe.Write([]byte("usage-journal-probe"))
	syncErr := probe.Sync()
	closeErr := probe.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return nil, err
	}
	renamed := name + ".renamed"
	if err := os.Rename(name, renamed); err != nil {
		return nil, err
	}
	defer os.Remove(renamed)
	if err := syncDirectory(dir); err != nil {
		return nil, err
	}
	if err := os.Remove(renamed); err != nil {
		return nil, err
	}
	if err := syncDirectory(dir); err != nil {
		return nil, err
	}
	return &Journal{dir: dir}, nil
}

func (j *Journal) Put(event usagetracking.UsageEvent) error {
	body, err := json.Marshal(event)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(j.dir, ".pending-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(body); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(tmp, filepath.Join(j.dir, uuid.NewString()+".json")); err != nil {
		return err
	}
	return syncDirectory(j.dir)
}

func (j *Journal) Pending(limit int) ([]usagetracking.JournalEntry, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	files, err := os.ReadDir(j.dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, file := range files {
		if !file.IsDir() && strings.HasSuffix(file.Name(), ".json") {
			names = append(names, file.Name())
		}
	}
	sort.Strings(names)
	start := sort.SearchStrings(names, j.after)
	if start < len(names) && names[start] == j.after {
		start++
	}
	var out []usagetracking.JournalEntry
	for n := 0; n < len(names) && n < limit; n++ {
		name := names[(start+n)%len(names)]
		j.after = name
		body, err := os.ReadFile(filepath.Join(j.dir, name)) //nolint:gosec // name comes from listing the journal's own directory
		if err != nil {
			return out, err
		}
		var event usagetracking.UsageEvent
		if err := json.Unmarshal(body, &event); err != nil {
			// Preserve corrupt evidence for operator repair; never silently delete it.
			return out, fmt.Errorf("usage journal %s requires repair: %w", name, err)
		}
		out = append(out, usagetracking.JournalEntry{ID: name, Event: event})
	}
	return out, nil
}

func (j *Journal) Ack(id string) error {
	if filepath.Base(id) != id || !strings.HasSuffix(id, ".json") {
		return fmt.Errorf("invalid journal id")
	}
	if err := os.Remove(filepath.Join(j.dir, id)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return syncDirectory(j.dir)
}

func (j *Journal) Depth() (int, error) {
	files, err := os.ReadDir(j.dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, f := range files {
		if !f.IsDir() && strings.HasSuffix(f.Name(), ".json") {
			n++
		}
	}
	return n, nil
}

// Stats returns the backlog depth and the modification time of its oldest
// entry (the time Put made it durable), for the oldest-pending-age gauge. An
// entry removed between the listing and its stat is skipped.
func (j *Journal) Stats() (int, time.Time, error) {
	files, err := os.ReadDir(j.dir)
	if err != nil {
		return 0, time.Time{}, err
	}
	n := 0
	var oldest time.Time
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		n++
		info, err := f.Info()
		if err != nil {
			continue
		}
		if oldest.IsZero() || info.ModTime().Before(oldest) {
			oldest = info.ModTime()
		}
	}
	return n, oldest, nil
}
