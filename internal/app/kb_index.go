// SPDX-License-Identifier: Apache-2.0

package app

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/okf"
)

const kbIndexUsage = "usage: lore kb index <dir> [--check] [--init]"

// generatedFiles are the bundle files `lore kb index` rebuilds. header is what --init
// puts above the block of a file that does not exist yet.
var generatedFiles = []struct {
	name, header string
	build        func([]byte, []catalog.Entry) ([]byte, bool)
}{
	{"index.md", "", okf.BuildIndex},
	{"log.md", "# Knowledge catalog update log\n", okf.BuildLog},
}

// runKBIndex rebuilds the generated blocks of index.md and log.md from the entries in <dir>.
// --check writes nothing and fails when a block is out of date; --init adds the block to a
// file that has none. A file without a block is otherwise left alone.
func runKBIndex(args []string, w io.Writer) error {
	fset := flag.NewFlagSet("kb index", flag.ContinueOnError)
	check := fset.Bool("check", false, "write nothing; fail when a file is out of date")
	initBlock := fset.Bool("init", false, "add a generated block to a file that has none")
	rest, err := parseInterleaved(fset, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return errors.New(kbIndexUsage)
	}
	dir := rest[0]
	entries, skipped, err := catalog.Load(dir)
	if err != nil {
		return fmt.Errorf("load catalog %s: %w", dir, err)
	}
	for _, s := range skipped {
		_, _ = fmt.Fprintf(os.Stderr, "warning: not listed, unreadable entry: %s\n", s)
	}
	// The catalog is written by pull requests and this runs in CI: a Root keeps a symlinked
	// index.md from reading or writing outside it.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	var stale []string
	var failed []error
	for _, f := range generatedFiles {
		existing, err := root.ReadFile(f.name)
		missing := errors.Is(err, fs.ErrNotExist)
		if err != nil && !missing {
			failed = append(failed, fmt.Errorf("read %s: %w", f.name, err))
			continue
		}
		in := existing
		if *initBlock {
			if missing {
				in = []byte(f.header)
			}
			in = okf.AppendGeneratedBlock(in)
		}
		out, ok := f.build(in, entries)
		switch {
		case !ok && okf.HasGeneratedMarkers(in):
			failed = append(failed, fmt.Errorf("%s: its generated block is broken: want one start marker line followed by one end marker line", f.name))
		case !ok:
			_, _ = fmt.Fprintf(w, "%s: no generated block, left alone (--init adds one)\n", f.name)
		case !missing && slices.Equal(out, existing):
			_, _ = fmt.Fprintf(w, "%s: up to date\n", f.name)
		case *check:
			_, _ = fmt.Fprintf(w, "%s: out of date\n", f.name)
			stale = append(stale, f.name)
		default:
			if err := root.WriteFile(f.name, out, 0o644); err != nil {
				failed = append(failed, fmt.Errorf("write %s: %w", f.name, err))
				continue
			}
			_, _ = fmt.Fprintf(w, "%s: updated\n", f.name)
		}
	}
	if len(stale) > 0 {
		failed = append(failed, fmt.Errorf("out of date: %s (run `lore kb index %s`)", strings.Join(stale, ", "), dir))
	}
	return errors.Join(failed...)
}
