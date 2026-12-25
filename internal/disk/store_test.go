package disk

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func openStore(t *testing.T, dir string, limit int64) *Store {
	t.Helper()
	s, err := Open(dir, limit, time.Hour, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func begin(t *testing.T, s *Store, key string, size int64) *Pending {
	t.Helper()
	p, err := s.Begin(key, size)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.File().Close() })
	return p
}

func put(t *testing.T, s *Store, key, body string) {
	t.Helper()
	p := begin(t, s, key, int64(len(body)))
	if _, err := p.File().WriteString(body); err != nil {
		t.Fatal(err)
	}
	if err := p.Commit(nil); err != nil {
		t.Fatal(err)
	}
}

func checkBody(t *testing.T, f *os.File, want string) {
	t.Helper()
	got, err := io.ReadAll(io.NewSectionReader(f, 0, int64(len(want)+1)))
	if err != nil || string(got) != want {
		t.Fatalf("read %q, %v; want %q", got, err, want)
	}
}

func hit(t *testing.T, s *Store, key, body string, stale bool) Meta {
	t.Helper()
	f, m, gotStale := s.Lookup(key)
	if f == nil {
		t.Fatalf("unexpected miss: %s", key)
	}
	defer f.Close()
	if gotStale != stale || m.Size != int64(len(body)) {
		t.Fatalf("%s: size=%d stale=%t, want %d %t", key, m.Size, gotStale, len(body), stale)
	}
	checkBody(t, f, body)
	return m
}

func miss(t *testing.T, s *Store, key string) {
	t.Helper()
	f, _, stale := s.Lookup(key)
	if f != nil {
		f.Close()
		t.Fatalf("unexpected hit: %s", key)
	}
	if stale {
		t.Fatalf("miss marked stale: %s", key)
	}
}

func stats(t *testing.T, s *Store, bytes, files int64) {
	t.Helper()
	if b, n := s.Stats(); b != bytes || n != files {
		t.Fatalf("got %d bytes, %d files; want %d, %d", b, n, bytes, files)
	}
}

func TestRestartRestoresAccessOrderAndHeaders(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, 7)
	// Stored times alone cannot reconstruct this access order.
	stored := time.Now().UTC()
	s.now = func() time.Time { return stored }
	header := http.Header{"Etag": {`"v1"`}}
	p := begin(t, s, "a", 3)
	if _, err := p.File().WriteString("aaa"); err != nil {
		t.Fatal(err)
	}
	if err := p.Commit(header); err != nil {
		t.Fatal(err)
	}
	header["Etag"][0] = "changed"
	put(t, s, "b", "bbbb")
	m := hit(t, s, "a", "aaa", false)
	if m.Header.Get("ETag") != `"v1"` {
		t.Fatal("published header aliases producer state")
	}
	m.Header["Etag"][0] = "changed"
	if hit(t, s, "a", "aaa", false).Header.Get("ETag") != `"v1"` {
		t.Fatal("published header aliases lookup result")
	}
	s = openStore(t, dir, 7)
	stats(t, s, 7, 2)
	put(t, s, "c", "cccc")
	miss(t, s, "b")
	m = hit(t, s, "a", "aaa", false)
	if !m.Stored.Equal(stored) || m.Header.Get("ETag") != `"v1"` {
		t.Fatalf("restart changed metadata: %+v", m)
	}
	// Reducing the limit on restart must evict the LRU, not the oldest write.
	s = openStore(t, dir, 4)
	miss(t, s, "c")
	hit(t, s, "a", "aaa", false)
	stats(t, s, 3, 1)
}

func TestReservationsAndOpenDescriptors(t *testing.T) {
	s := openStore(t, t.TempDir(), 8)
	put(t, s, "old", "old")
	reader, _, _ := s.Lookup("old")
	if reader == nil {
		t.Fatal("old missing")
	}
	defer reader.Close()
	a := begin(t, s, "a", 3)
	if _, err := a.File().WriteString("ab"); err != nil {
		t.Fatal(err)
	}
	miss(t, s, "a")
	for _, size := range []int64{-1, 6, 9} {
		if p, err := s.Begin("bypass", size); err == nil {
			p.Abort()
			p.File().Close()
			t.Fatalf("accepted reservation %d with only 5 reservable bytes", size)
		}
	}
	hit(t, s, "old", "old", false)
	b := begin(t, s, "b", 5)
	miss(t, s, "old")
	checkBody(t, reader, "old")
	stats(t, s, 0, 0)
	a.Abort()
	checkBody(t, a.File(), "ab")
	put(t, s, "a", "abc")
	if _, err := b.File().WriteString("12345"); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(nil); err != nil {
		t.Fatal(err)
	}
	stats(t, s, 8, 2)
	checkBody(t, b.File(), "12345")
}

func TestPublishValidatesSizeAndReplacesAtomically(t *testing.T) {
	s := openStore(t, t.TempDir(), 6)
	put(t, s, "file", "old")
	for _, body := range []string{"ab", "abcd", "new"} {
		p := begin(t, s, "file", 3)
		if _, err := p.File().WriteString(body); err != nil {
			t.Fatal(err)
		}
		hit(t, s, "file", "old", false)
		err := p.Commit(nil)
		if (err == nil) != (body == "new") {
			t.Fatalf("commit %q: %v", body, err)
		}
		checkBody(t, p.File(), body)
		stats(t, s, 3, 1)
	}
	hit(t, openStore(t, s.dir, 6), "file", "new", false)
}

func TestReplacedPendingPathCannotPublish(t *testing.T) {
	s := openStore(t, t.TempDir(), 3)
	p := begin(t, s, "file", 3)
	if _, err := p.File().WriteString("abc"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p.File().Name()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("elsewhere", p.File().Name()); err != nil {
		t.Fatal(err)
	}
	if err := p.Commit(nil); err == nil {
		t.Fatal("published replaced pending path")
	}
	checkBody(t, p.File(), "abc")
	miss(t, s, "file")
	put(t, s, "file", "new")
	hit(t, s, "file", "new", false)
}

func TestFreshStaleAndCleanupBoundaries(t *testing.T) {
	s := openStore(t, t.TempDir(), 10)
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	put(t, s, "one", "one")
	put(t, s, "two", "two")
	now = now.Add(time.Hour - time.Nanosecond)
	hit(t, s, "one", "one", false)
	now = now.Add(time.Nanosecond)
	hit(t, s, "one", "one", true)
	now = now.Add(time.Minute - time.Nanosecond)
	s.Cleanup()
	hit(t, s, "one", "one", true)
	put(t, s, "new", "new")
	now = now.Add(time.Nanosecond)
	miss(t, s, "one")
	stats(t, s, 6, 2)
	s.Cleanup()
	stats(t, s, 3, 1)
	hit(t, s, "new", "new", false)
	miss(t, openStore(t, s.dir, 10), "two")
}

func TestRecoveryDropsIncompleteAndOrphanedFiles(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, 100)
	s.now = func() time.Time { return time.Unix(1, 0) }
	put(t, s, "expired", "old")
	s.now = time.Now
	for _, key := range []string{"short", "corrupt", "no-sidecar", "no-data"} {
		put(t, s, key, "body")
		e := s.items[digest(key)].Value.(*entry)
		var err error
		switch key {
		case "short":
			err = os.Truncate(s.path(e.data), 3)
		case "corrupt":
			err = os.WriteFile(s.path(e.sidecar), []byte("{"), 0600)
		case "no-sidecar":
			err = os.Remove(s.path(e.sidecar))
		case "no-data":
			err = os.Remove(s.path(e.data))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{digest("partial") + ".part", digest("partial") + ".tmp", "keep"} {
		if err := os.WriteFile(s.path(name), []byte("partial"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s = openStore(t, dir, 100)
	stats(t, s, 0, 0)
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 || files[0].Name() != "keep" {
		t.Fatalf("unexpected files after recovery: %v, %v", files, err)
	}
}

func TestPathsAndSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	if err := os.WriteFile(outside, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(root, "link")
	if err := os.Symlink(root, linked); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(linked, 10, time.Hour, 0); err == nil {
		t.Fatal("opened symlink directory")
	}
	s := openStore(t, filepath.Join(root, "cache"), 10)
	key := "../outside"
	for _, restart := range []bool{false, true} {
		put(t, s, key, "public")
		e := s.items[digest(key)].Value.(*entry)
		path := s.path(e.data)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, path); err != nil {
			t.Fatal(err)
		}
		if restart {
			s = openStore(t, s.dir, 10)
		}
		miss(t, s, key)
		stats(t, s, 0, 0)
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "secret" {
		t.Fatalf("outside file changed: %q, %v", b, err)
	}
}

func TestConcurrentReservations(t *testing.T) {
	s := openStore(t, t.TempDir(), 6)
	var wg sync.WaitGroup
	accepted := make(chan *Pending, 10)
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if p, err := s.Begin(fmt.Sprint(i), 3); err == nil {
				accepted <- p
			}
		}()
	}
	wg.Wait()
	close(accepted)
	if n := len(accepted); n != 2 {
		t.Errorf("reserved %d concurrent downloads, want 2", n)
	}
	for p := range accepted {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer p.File().Close()
			if _, err := p.File().WriteString("abc"); err != nil {
				p.Abort()
				t.Error(err)
				return
			}
			if err := p.Commit(nil); err != nil {
				t.Error(err)
			}
			s.Cleanup()
		}()
	}
	wg.Wait()
	stats(t, s, 6, 2)
}
