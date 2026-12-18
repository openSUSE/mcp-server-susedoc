package docparse

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// textStore holds the markdown of the chapters that do not come from a dump
// file: chapters parsed from markdown, DocBook or text are appended to mem as
// they are added and read back from there when the chapter is served.
// Chapters loaded from a dump file only hold a textRef pointing at the dump
// file; their text is read from the file when the chapter is served, so it
// is not kept on the heap.
// The corpus is built in a single goroutine before it is served, so mem is
// only appended to and never read at the same time and needs no lock.
type textStore struct {
	mem []string
}

// textRef is where a chapter's text is kept. It has three states: the two
// stored ones, built by the only constructors memRef and dumpChapterRef, and
// the zero value of a chapter whose text is not stored. set marks the stored
// states and is what Corpus.Text, Corpus.storeText and textStore.get check;
// mem only tells get where a stored text is kept, in textStore.mem or in a
// dump file:
//
//   - the zero value: the text is not stored and reads as "", see Corpus.Text;
//   - mem: the text is kept in textStore.mem at index;
//   - a dump file: the text is kept in file at index.
type textRef struct {
	file  string // path of the dump file holding the chapter's text, empty for a mem ref
	index int    // index of the chapter in the dump file, or into textStore.mem
	mem   bool   // the text is in textStore.mem, not in a dump file
	set   bool   // the text is stored at all, in mem or in a dump file
}

// dumpChapterRef returns a ref for chapter i of the dump file file. The text
// is read from the file when the chapter is served, see textStore.get.
func dumpChapterRef(file string, i int) textRef {
	return textRef{file: file, index: i, set: true}
}

// memRef keeps text in the store and returns a ref to it.
func (s *textStore) memRef(text string) textRef {
	s.mem = append(s.mem, text)
	return textRef{index: len(s.mem) - 1, mem: true, set: true}
}

// get returns the text r refers to, or "" if it cannot be read: the dump
// file r points at cannot be opened or does not hold that chapter.
func (s *textStore) get(r textRef) string {
	if !r.set {
		return ""
	}
	if r.mem {
		if r.index < 0 || r.index >= len(s.mem) {
			return ""
		}
		return s.mem[r.index]
	}
	text, err := readDumpChapter(r.file, r.index)
	if err != nil {
		debugf("reading chapter text: %v", err)
		return ""
	}
	return text
}

// close drops the texts kept in memory. They cannot be read after.
func (s *textStore) close() error {
	s.mem = nil
	return nil
}

// readDumpChapter streams the dump file file and returns the text field of
// its chapter index. The file is decoded from the start every time and the
// other chapters are skipped without being kept, so reading a chapter does
// not put the dump on the heap.
func readDumpChapter(file string, index int) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return chapterText(file, f, index)
}

// chapterText returns the text field of chapter index of the dump format
// document read from r, see DumpDocument.
func chapterText(name string, r io.Reader, index int) (string, error) {
	dec := json.NewDecoder(bufio.NewReader(r))
	t, err := dec.Token()
	if err != nil {
		return "", err
	}
	if d, ok := t.(json.Delim); !ok || d != '{' {
		return "", fmt.Errorf("%s is not a dump document", name)
	}
	version := 0
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return "", err
		}
		k, _ := key.(string)
		switch k {
		case "version":
			if err := dec.Decode(&version); err != nil {
				return "", err
			}
			if version != DumpVersion {
				return "", fmt.Errorf("unknown dump format version %d", version)
			}
		case "document":
			text, ok, err := documentChapterText(dec, index)
			if err != nil {
				return "", err
			}
			if ok {
				return text, nil
			}
		default:
			if err := skipValue(dec); err != nil {
				return "", err
			}
		}
	}
	return "", fmt.Errorf("chapter %d not in %s", index, name)
}

// documentChapterText reads the value of the "document" key of a dump
// document, whose opening brace dec has just read, and returns the text
// field of its chapter index. ok reports whether the chapter was found.
func documentChapterText(dec *json.Decoder, index int) (string, bool, error) {
	t, err := dec.Token()
	if err != nil {
		return "", false, err
	}
	if d, ok := t.(json.Delim); !ok || d != '{' {
		return "", false, errors.New("dump document is not an object")
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return "", false, err
		}
		if k, _ := key.(string); k != "chapters" {
			if err := skipValue(dec); err != nil {
				return "", false, err
			}
			continue
		}
		t, err := dec.Token()
		if err != nil {
			return "", false, err
		}
		if d, ok := t.(json.Delim); !ok || d != '[' {
			return "", false, errors.New("dump chapters is not an array")
		}
		for n := 0; dec.More(); n++ {
			if n == index {
				var ch struct {
					Text string `json:"text"`
				}
				if err := dec.Decode(&ch); err != nil {
					return "", false, err
				}
				return ch.Text, true, nil
			}
			if err := skipValue(dec); err != nil {
				return "", false, err
			}
		}
		break // the chapters array is done
	}
	return "", false, nil
}

// skipValue reads and drops the next value of dec, however deeply nested.
func skipValue(dec *json.Decoder) error {
	t, err := dec.Token()
	if err != nil {
		return err
	}
	d, ok := t.(json.Delim)
	if !ok || (d != '{' && d != '[') {
		return nil
	}
	for depth := 1; depth > 0; {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		if d, ok := t.(json.Delim); ok {
			switch d {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}
	return nil
}
