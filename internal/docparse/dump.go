package docparse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"mcp-server-susedoc/internal/debug"

	"golang.org/x/sync/errgroup"
)

var debugf = debug.New("docparse")

// DumpVersion is the version of the dump format, for future compatibility.
// Version 1 held the whole corpus in one file, version 2 holds one document
// per file, version 3 merges the chapter's file_path and source_path into
// file, drops its start and end lines and holds xrefs as plain linkends.
const DumpVersion = 3

// The dump format holds the MCP surface of every document and chapter (id,
// title, summary, distro, product, file, commands, sections, xrefs, license), plus
// each chapter's markdown, so that a corpus read back from it is self
// sufficient and can be served without the original sources. The prose of a
// chapter is not part of it, it is recreated from the markdown, see ProseOf.
// Format specific extras (like the DocBook provenance) are not part of it either.

// ProseOf returns the running text of a chapter's markdown lines, without
// code, for glossary matching. It is set by the markdown package; if it is
// nil, the whole markdown is taken as prose.
var ProseOf func(lines []string) string

type dumpChapter struct {
	ID       string    `json:"id"`
	Title    string    `json:"chapter_title"`
	Summary  string    `json:"summary,omitempty"`
	File     string    `json:"file,omitempty"`
	Commands []string  `json:"commands,omitempty"`
	Sections []Section `json:"sections,omitempty"`
	Xrefs    []string  `json:"xrefs,omitempty"`
	Text     string    `json:"text"`
}

type dumpDocument struct {
	ID       string        `json:"id"`
	Title    string        `json:"title"`
	Summary  string        `json:"summary"`
	Distro   Distro        `json:"distro"`
	Product  Product       `json:"product"`
	Chapters []dumpChapter `json:"chapters"`
	License  string        `json:"license,omitempty"`
}

// dumpFile is one file of a dump: a single document with the glossary entries
// it defines or its chapters mention.
type dumpFile struct {
	Version  int             `json:"version"`
	Document dumpDocument    `json:"document"`
	Glossary []GlossaryEntry `json:"glossary,omitempty"`
}

// Export writes every document of the corpus to dir as <id>.json in the dump
// format, see DumpDocument. Finish must have been called.
func (c *Corpus) Export(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// every document gets its own slot, so all failures are reported and not
	// just the first one, as errgroup would do
	errs := make([]error, len(c.Documents))
	var g errgroup.Group
	// bound the number of files open at once
	g.SetLimit(runtime.GOMAXPROCS(0))
	for i := range c.Documents {
		d := &c.Documents[i]
		if d.ID == "" || d.ID != filepath.Base(d.ID) || strings.HasPrefix(d.ID, ".") {
			errs[i] = fmt.Errorf("document id %q is not usable as file name", d.ID)
			continue
		}
		g.Go(func() error {
			f, err := os.Create(filepath.Join(dir, d.ID+".json"))
			if err != nil {
				errs[i] = err
				return nil
			}
			debugf("dumping %s", d.ID)
			err = c.DumpDocument(f, d)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				errs[i] = fmt.Errorf("%s: %w", d.ID, err)
			}
			return nil
		})
	}
	_ = g.Wait()
	return errors.Join(errs...)
}

// DumpDocument writes the document d of the corpus to w in the dump format,
// together with the glossary entries it defines or its chapters mention, in
// term order, so that the
// file can be read back on its own, see Load. Finish must have been called.
func (c *Corpus) DumpDocument(w io.Writer, d *Document) error {
	out := dumpFile{Version: DumpVersion, Document: dumpDocument{
		ID: d.ID, Title: d.Title, Summary: d.Summary, Distro: d.Distro, Product: d.Product,
		License: d.License, Chapters: make([]dumpChapter, 0, len(d.Chapters)),
	}}
	var terms []string
	for _, e := range d.Glossary {
		terms = append(terms, e.Term)
	}
	for j := range d.Chapters {
		ch := &d.Chapters[j]
		out.Document.Chapters = append(out.Document.Chapters, dumpChapter{
			ID: ch.ID, Title: ch.Title, Summary: ch.Summary, File: ch.File,
			Commands: ch.Commands, Sections: ch.Sections, Xrefs: ch.Xrefs,
			Text: c.Text(ch),
		})
		terms = append(terms, c.chapterTermsOf(ch)...)
	}
	slices.SortFunc(terms, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	terms = slices.CompactFunc(terms, strings.EqualFold)
	out.Glossary = c.GlossaryFor(terms)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// Import reads the dump files at path into the corpus: path itself if it is a
// file, and otherwise every *.json file in path and,
// recursively, in its subdirectories, following symbolic links. The files are
// read in parallel, into their own parts, and added in file order, so the
// document order and the first definition winning for a glossary term stay
// deterministic. Files that cannot be read are skipped: the corpus holds what
// was read and the error, if any, joins the reasons the others were skipped.
// If ctx is cancelled the remaining files are not read and ctx.Err() is
// returned. Finish must be called once the corpus is complete.
func (c *Corpus) Import(ctx context.Context, path string) error {
	files, err := dumpFiles(path, map[string]bool{})
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no dump files in %s", path)
	}
	parts := make([]Part, len(files))
	errs := make([]error, len(files))
	g, gctx := errgroup.WithContext(ctx)
	// bound the number of files open at once
	g.SetLimit(runtime.GOMAXPROCS(0))
	for i, name := range files {
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			f, err := os.Open(name)
			if err != nil {
				errs[i] = fmt.Errorf("%s: %w", name, err)
				return nil
			}
			parts[i], err = loadFile(f, name, nil)
			_ = f.Close()
			if err != nil {
				errs[i] = fmt.Errorf("%s: %w", name, err)
			}
			for _, d := range parts[i].Documents {
				debug.Printf("import", "imported %s: document %s with %d chapters", name, d.ID, len(d.Chapters))
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	// a file that cannot be read leaves an empty part
	for i := range parts {
		c.Add(parts[i])
		parts[i] = Part{} // its chapters only refer to the dump file now
	}
	return errors.Join(errs...)
}

// dumpFiles returns the dump files at path, see Import, in lexical order.
// seen holds the directories already visited, to break symbolic link loops.
func dumpFiles(path string, seen map[string]bool) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return []string{path}, nil
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	if seen[real] {
		return nil, nil
	}
	seen[real] = true
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		name := filepath.Join(path, e.Name())
		info, err := os.Stat(name)
		if err != nil {
			continue // dangling symbolic link
		}
		if info.IsDir() {
			sub, err := dumpFiles(name, seen)
			if err != nil {
				return nil, err
			}
			files = append(files, sub...)
		} else if strings.HasSuffix(e.Name(), ".json") {
			files = append(files, name)
		}
	}
	return files, nil
}

// Load reads one dump file written by DumpDocument from r and adds its
// document, glossary and text to c, as Add does. The chapter texts are not
// read from r but kept as they are read: r is a stream, so the text of each
// chapter is held in memory. Finish must be called once c is complete.
func (c *Corpus) Load(r io.Reader) error {
	p, err := loadFile(r, "", c.texts)
	if err != nil {
		return err
	}
	c.Add(p)
	return nil
}

// loadFile reads one dump file written by DumpDocument from r into a Part.
// The chapters refer to their text where it is kept, not in the Part: if
// name is the path of the dump file, the chapter text is read from it when
// the chapter is served, see textStore.get; if name is "" (the dump was read
// from a stream that cannot be read again) the text is kept in the store
// instead. The offset is not used, as the chapter index within a file is
// unique. Adding the Part to a corpus is the caller's job, so it can be done
// after the files are all read, in order.
func loadFile(r io.Reader, name string, store *textStore) (Part, error) {
	var in dumpFile
	if err := json.NewDecoder(r).Decode(&in); err != nil {
		return Part{}, err
	}
	if in.Version != DumpVersion {
		return Part{}, fmt.Errorf("unknown dump format version %d", in.Version)
	}
	d := &in.Document
	doc := Document{
		ID: d.ID, Title: d.Title, Summary: d.Summary, Distro: d.Distro, Product: d.Product,
		License: d.License, Glossary: in.Glossary, Chapters: make([]Chapter, 0, len(d.Chapters)),
	}
	p := Part{Glossary: in.Glossary}
	for j := range d.Chapters {
		ch := &d.Chapters[j]
		lines := strings.Split(ch.Text, "\n")
		prose := ch.Text
		if ProseOf != nil {
			prose = ProseOf(lines)
		}
		corpusChapter := Chapter{
			ID: ch.ID, Title: ch.Title, Summary: ch.Summary, File: ch.File,
			Commands: ch.Commands, Sections: ch.Sections, Xrefs: ch.Xrefs,
			Start: 1, End: uint(len(lines)), Prose: prose,
		}
		if name != "" {
			corpusChapter.text = dumpChapterRef(name, j)
		} else {
			corpusChapter.text = store.memRef(ch.Text)
		}
		doc.Chapters = append(doc.Chapters, corpusChapter)
	}
	p.Documents = append(p.Documents, doc)
	return p, nil
}
