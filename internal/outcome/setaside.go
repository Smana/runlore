// SPDX-License-Identifier: Apache-2.0

package outcome

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	loadTries = 3
	// asideKept is how many set-aside files stay on disk.
	asideKept   = 3
	asideMarker = ".unreadable-"
)

// retryDelay separates the load tries. A variable so that tests set it to zero.
var retryDelay = time.Second

// rename moves the unreadable file. A variable so that a test can lose the race.
var rename = os.Rename

// OpenOrSetAside opens the ledger like NewWithMaxEvents, forgetting the triggers not
// seen for forgetAfter (0 keeps everything). When the file cannot be read after three
// tries, or holds no valid line at all, it is renamed and an empty ledger is opened.
// aside is the new name, empty when nothing was moved. When the rename fails, the
// returned ledger is disabled and err says why: the caller logs it and goes on.
func OpenOrSetAside(path string, maxEvents int, forgetAfter time.Duration) (l *Ledger, aside string, err error) {
	var loadErr error
	for try := range loadTries {
		if try > 0 {
			time.Sleep(retryDelay)
		}
		l, loadErr = load(path, maxEvents, forgetAfter)
		if loadErr == nil {
			break
		}
	}
	if loadErr == nil {
		if l.loadedEvents > 0 || l.corruptLines == 0 {
			return l, "", nil
		}
		loadErr = fmt.Errorf("no valid line, %d corrupt", l.corruptLines)
	}
	aside = path + asideMarker + time.Now().UTC().Format("20060102T150405Z")
	switch err := rename(path, aside); {
	case errors.Is(err, fs.ErrNotExist):
		aside = "" // another replica moved it first, and says so
	case err != nil:
		return disabled(), "", fmt.Errorf("set the ledger aside after %w: %w", loadErr, err)
	default:
		slog.Default().Warn("outcome ledger: set aside", "err", loadErr, "path", path, "aside", aside)
	}
	pruneAside(path)
	if l, err = load(path, maxEvents, forgetAfter); err != nil {
		return disabled(), aside, fmt.Errorf("open an empty ledger: %w", err)
	}
	return l, aside, nil
}

// disabled is the no-op ledger of an empty path, which cannot fail to load.
func disabled() *Ledger {
	l := &Ledger{log: slog.Default()}
	l.resetStateLocked()
	return l
}

// pruneAside keeps the newest asideKept set-aside files of path. Their names end in a
// UTC time, so they sort by age. It never removes a directory that holds something.
func pruneAside(path string) {
	dir, prefix := filepath.Dir(path), filepath.Base(path)+asideMarker
	entries, err := os.ReadDir(dir)
	if err != nil {
		slog.Default().Warn("outcome ledger: cannot list set-aside files", "err", err, "dir", dir)
		return
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	for _, name := range names[:max(0, len(names)-asideKept)] {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			slog.Default().Warn("outcome ledger: cannot remove an old set-aside file", "err", err, "file", name)
		}
	}
}
