package disk

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"strconv"
	"syscall"
)

// Only these flat names belong to the cache. Never take paths from JSON.
var (
	sidecarName    = regexp.MustCompile(`^([0-9]{20})\.(([a-f0-9]{64})\.[0-9]{20}\.data)\.json$`)
	payloadName    = regexp.MustCompile(`^([a-f0-9]{64})\.(part|tmp|[0-9]{20}\.data)$`)
	errInvalidFile = errors.New("invalid cache file")
)

// Bound allocations even if a sidecar is corrupt or has been replaced.
const maxMetaSize = 1 << 20

func openRegular(path string, size int64) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Size() != size) {
		err = errInvalidFile
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func writeMeta(path string, m Meta) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if len(b) > maxMetaSize {
		return errors.New("cache metadata too large")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(path)
	}
	return err
}

func (s *Store) readEntry(e *entry, file os.DirEntry) error {
	info, err := file.Info()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > maxMetaSize {
		return errInvalidFile
	}
	f, err := openRegular(s.path(e.sidecar), info.Size())
	if err != nil {
		return err
	}
	defer f.Close()
	b := make([]byte, info.Size())
	if _, err := io.ReadFull(f, b); err != nil {
		return err
	}
	if json.Unmarshal(b, &e.Meta) != nil || e.Stored.IsZero() || e.Size < 0 || e.Size > s.limit {
		return errInvalidFile
	}
	data, err := os.Lstat(s.path(e.data))
	if err != nil {
		return err
	}
	if !data.Mode().IsRegular() || data.Size() != e.Size {
		return errInvalidFile
	}
	return nil
}

func (s *Store) restore() error {
	files, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	now := s.now()
	// ReadDir sorts by name. Replaying sidecars in access order recovers LRU
	// and resolves a crash between publishing and retiring two generations.
	for _, file := range files {
		parts := sidecarName.FindStringSubmatch(file.Name())
		if parts == nil || file.IsDir() {
			continue
		}
		order, parseErr := strconv.ParseUint(parts[1], 10, 64)
		e := &entry{id: parts[3], data: parts[2], sidecar: file.Name()}
		err := s.readEntry(e, file)
		if err != nil && !errors.Is(err, errInvalidFile) && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err != nil || parseErr != nil || s.expired(e, now) {
			if err := os.Remove(s.path(file.Name())); err != nil {
				return err
			}
			continue
		}
		s.order = order
		if err := s.makeRoom(e.Size); err != nil {
			return err
		}
		if err := s.insert(e); err != nil {
			return err
		}
	}
	// Only referenced complete payloads survive. Files already retired by LRU
	// may still appear in the original directory snapshot.
	for _, file := range files {
		parts := payloadName.FindStringSubmatch(file.Name())
		if parts == nil || file.IsDir() {
			continue
		}
		if el := s.items[parts[1]]; el != nil && el.Value.(*entry).data == file.Name() {
			continue
		}
		if err := os.Remove(s.path(file.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
