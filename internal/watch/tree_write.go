package watch

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"syscall"
	"time"
)

// What one look at a tree may cost the pass it is part of.
const (
	treeEntries = 50_000
	treeLook    = 200 * time.Millisecond
)

// treeWrite is when a file under dir was written, after after and by now: the first such write it
// finds, from the top down, or zero when it finds none, cannot read a dir, or has read entries or
// for treeLook. It skips .git and follows no link. A time past now is a file's own claim and proves nothing.
func treeWrite(dir string, after, now time.Time, entries int) time.Time {
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return time.Time{}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return time.Time{}
	}
	defer root.Close()
	end := time.Now().Add(treeLook)
	for dirs := []string{"."}; len(dirs) > 0; dirs = dirs[1:] {
		at, sub, ok := dirWrite(root, dirs[0], after, now, &entries, end)
		if !at.IsZero() || !ok {
			return at
		}
		dirs = append(dirs, sub...)
	}
	return time.Time{}
}

// dirWrite is treeWrite of the files of dir alone, with the dirs in it; ok is false once the look
// is over.
func dirWrite(root *os.Root, dir string, after, now time.Time, left *int, end time.Time) (at time.Time, sub []string, ok bool) {
	f, err := root.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return at, nil, true // gone since it was listed, as a build's temporary dirs go
	}
	if err != nil {
		return at, nil, false
	}
	defer f.Close()
	for {
		ents, err := f.ReadDir(256)
		for _, d := range ents {
			if *left--; *left < 0 || time.Now().After(end) {
				return at, nil, false
			}
			switch {
			case d.Name() == ".git":
			case d.IsDir():
				sub = append(sub, path.Join(dir, d.Name()))
			case d.Type().IsRegular():
				fi, err := d.Info()
				if err == nil && fi.ModTime().After(after) && !fi.ModTime().After(now) {
					return fi.ModTime(), nil, true
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return at, sub, true
		}
		if err != nil {
			return at, nil, false
		}
	}
}
