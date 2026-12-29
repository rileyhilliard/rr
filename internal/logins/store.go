package logins

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// A file's name holds the whole record. Creation and renaming each take
// one operation, so a killed writer never leaves a partial record.
type store struct {
	dir     string
	records map[string][]record
}

func key(alias string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(alias)))
}

func (r record) name() string {
	return fmt.Sprintf("%s.%s.%d.%d.%s", r.key, r.id, r.at.UnixNano(), r.prior, r.kind)
}

// A reservation counts only while its owner is alive (see active).
func (r record) reserved() bool {
	return r.kind == dialing || r.kind == probing
}

func parse(name string) (record, bool) {
	parts := strings.Split(name, ".")
	if len(parts) != 5 || len(parts[0]) != sha256.Size*2 || parts[1] == "" {
		return record{}, false
	}
	ns, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return record{}, false
	}
	prior, err := strconv.Atoi(parts[3])
	if err != nil || prior < 0 {
		return record{}, false
	}
	switch parts[4] {
	case dialing, probing, asking, login, "rr ps", "rr status", "rr monitor --once":
		return record{parts[0], parts[1], parts[4], time.Unix(0, ns), prior}, true
	default:
		return record{}, false
	}
}

// Only the transaction holds the directory's lock. Neither an SSH handshake
// nor a wait for a turn holds it. Closing the descriptor, including on
// process death, releases the lock. Removing its file would split the lock.
func transaction(ctx context.Context, dir string, update func(store) error) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || !privateDir(info) {
		return fmt.Errorf("%s isn't a private directory", dir)
	}
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close() // no data is written to the lock
	for {
		ok, err := tryLock(f)
		if err != nil {
			return err
		}
		if ok {
			break
		}
		if err := wait(ctx, recheck); err != nil {
			return err
		}
	}
	s := store{dir: dir, records: make(map[string][]record)}
	if err := s.read(); err != nil {
		return err
	}
	return update(s)
}

func (s store) read() error {
	files, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, file := range files {
		r, ok := parse(file.Name())
		if !ok || !file.Type().IsRegular() {
			continue // leave unrelated files alone
		}
		if r.reserved() {
			active, err := s.active(r)
			if err != nil {
				return err
			}
			if !active {
				continue
			}
		}
		s.records[r.key] = append(s.records[r.key], r)
	}
	return nil
}

// A reservation is live only while its owner has the file locked. A kill
// before authentication leaves no login and doesn't cost the next rr a turn.
func (s store) active(r record) (bool, error) {
	f, err := os.OpenFile(filepath.Join(s.dir, r.name()), os.O_RDWR, 0)
	if err != nil {
		return false, err
	}
	free, err := tryLock(f)
	_ = f.Close() // releases only our test lock
	if err != nil || !free {
		return !free, err
	}
	return false, s.remove(r)
}

func (s store) add(alias, kind string, now time.Time) (record, *os.File, error) {
	r := record{key: key(alias), id: rand.Text(), kind: kind, at: now}
	f, err := os.OpenFile(filepath.Join(s.dir, r.name()), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	return r, f, err
}

func (s store) replace(old, next record) error {
	return os.Rename(filepath.Join(s.dir, old.name()), filepath.Join(s.dir, next.name()))
}

func (s store) remove(r record) error {
	err := os.Remove(filepath.Join(s.dir, r.name()))
	if errors.Is(err, os.ErrNotExist) {
		return nil // already gone
	}
	return err
}
