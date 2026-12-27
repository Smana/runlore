// SPDX-License-Identifier: Apache-2.0

package whatchanged

import (
	"bytes"
	"fmt"
	"path"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/diff"
	gitdiff "github.com/go-git/go-git/v5/utils/diff"
	"github.com/sergi/go-diff/diffmatchpatch"

	"github.com/Smana/runlore/internal/redact"
)

// withheld stands for the patch of a file that looks like it holds a Secret and
// cannot be read with certainty.
const withheld = "content withheld: looks like a Secret and cannot be parsed\n"

// codeExtensions are source and prose files. They name Secret kinds in passing and
// do not parse as manifests, so they are not judged as ones; redact.Secrets still
// reads their text.
var codeExtensions = map[string]bool{
	".c": true, ".cpp": true, ".cs": true, ".go": true, ".h": true, ".java": true, ".js": true,
	".jsx": true, ".kt": true, ".md": true, ".mdx": true, ".php": true, ".py": true, ".rb": true,
	".rs": true, ".scala": true, ".swift": true, ".ts": true, ".tsx": true,
}

// maskedFile is one changed file, ready to render.
type maskedFile struct {
	path     string
	patch    diff.FilePatch // nil when the content is withheld
	withheld bool
}

// maskFile replaces the values of the Secrets a file holds, on both sides, before
// the diff is computed: the whole content is there, a hunk's is not. What was
// masked is added to learned.
func maskFile(fp diff.FilePatch, learned *redact.Learned) maskedFile {
	out := maskedFile{path: filePatchPath(fp), patch: fp}
	if fp.IsBinary() {
		return out
	}
	from, to := fp.Files()
	for _, f := range []diff.File{from, to} {
		if f != nil {
			learned.Public(f.Path())
		}
	}
	if (from == nil || codeExtensions[path.Ext(from.Path())]) && (to == nil || codeExtensions[path.Ext(to.Path())]) {
		return out
	}
	var before, after strings.Builder
	for _, c := range fp.Chunks() {
		if c.Type() != diff.Add {
			before.WriteString(c.Content())
		}
		if c.Type() != diff.Delete {
			after.WriteString(c.Content())
		}
	}
	old, cur, values, held, err := redact.Manifest([]byte(before.String()), []byte(after.String()))
	learned.Add(values...)
	switch {
	case err != nil:
		return maskedFile{path: out.path, withheld: true}
	case !held:
		return out
	}
	out.patch = newPatch(from, to, old, cur)
	return out
}

// render encodes the file as a unified diff, without the values learned from any
// file of the same change.
func (f maskedFile) render(learned *redact.Learned) (string, error) {
	if f.withheld {
		return withheld, nil
	}
	var buf bytes.Buffer
	if err := diff.NewUnifiedEncoder(&buf, diff.DefaultContextLines).Encode(singleFilePatch{f.patch}); err != nil {
		return "", fmt.Errorf("encode %s: %w", f.path, err)
	}
	return learned.Scrub(buf.String()), nil
}

// rewrittenPatch is a FilePatch over masked contents.
type rewrittenPatch struct {
	from, to diff.File
	chunks   []diff.Chunk
}

func (p rewrittenPatch) IsBinary() bool                { return false }
func (p rewrittenPatch) Files() (diff.File, diff.File) { return p.from, p.to }
func (p rewrittenPatch) Chunks() []diff.Chunk          { return p.chunks }

// maskedBlob names a file by the hash of its masked content: the real blob's hash
// would let a guessed value be checked against it.
type maskedBlob struct {
	diff.File
	hash plumbing.Hash
}

func (b maskedBlob) Hash() plumbing.Hash { return b.hash }

type chunk struct {
	content string
	op      diff.Operation
}

func (c chunk) Content() string      { return c.content }
func (c chunk) Type() diff.Operation { return c.op }

func newPatch(from, to diff.File, before, after []byte) diff.FilePatch {
	p := rewrittenPatch{}
	if from != nil {
		p.from = maskedBlob{from, plumbing.ComputeHash(plumbing.BlobObject, before)}
	}
	if to != nil {
		p.to = maskedBlob{to, plumbing.ComputeHash(plumbing.BlobObject, after)}
	}
	for _, d := range gitdiff.Do(string(before), string(after)) {
		op := diff.Equal
		switch d.Type {
		case diffmatchpatch.DiffInsert:
			op = diff.Add
		case diffmatchpatch.DiffDelete:
			op = diff.Delete
		case diffmatchpatch.DiffEqual:
		}
		p.chunks = append(p.chunks, chunk{d.Text, op})
	}
	return p
}
