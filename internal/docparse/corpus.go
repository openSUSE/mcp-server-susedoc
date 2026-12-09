package docparse

import (
	"context"
	"maps"
	"math"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/hbollon/go-edlib"
)

// Corpus is the set of all parsed documents together with the merged glossary
// and the raw lines of every source file, so that chapter text can be served
// on demand.
type Corpus struct {
	Documents []Document               `json:"documents" yaml:"documents"`
	Glossary  map[string]GlossaryEntry `json:"glossary" yaml:"glossary"` // key: lower case term

	lines     map[string][]string  // source -> lines, see Chapter.LinesKey
	termDocs  map[string][]string  // glossary term -> ids of documents that use it
	ids       map[string]int       // document ids handed out, see AddDocument
	df        map[string]int       // number of chapters containing a word, for search
	total     int                  // number of chapters
	commands  []CommandHit         // every command of every chapter, see FindCommand
	xrefIndex map[string][]xrefLoc // navigable targets of every xml:id, see Finish
}

// xrefLoc is where a cross reference linkend navigates to within the corpus: a
// chapter, or a section within one.
type xrefLoc struct {
	docID     string
	chapterID string
	sectionID string
	title     string
	scope     string // "chapter" or "section"
}

// Part is what a parser read from one or more input files: the documents, the
// glossary entries they define and the source lines their chapters refer to.
type Part struct {
	Documents []Document
	Glossary  []GlossaryEntry
	Lines     map[string][]string // see Corpus.AddLines
}

// Merge appends the documents, glossary and lines of q to p.
func (p *Part) Merge(q Part) {
	p.Documents = append(p.Documents, q.Documents...)
	p.Glossary = append(p.Glossary, q.Glossary...)
	if p.Lines == nil {
		p.Lines = map[string][]string{}
	}
	maps.Copy(p.Lines, q.Lines)
}

// NewCorpus returns an empty corpus for a parser to fill with AddLines,
// AddDocument and AddGlossary. Finish must be called once it is complete.
func NewCorpus() *Corpus {
	return &Corpus{Documents: []Document{}, Glossary: map[string]GlossaryEntry{}, lines: map[string][]string{}, ids: map[string]int{}}
}

// Add merges the documents, glossary and lines of p into the corpus.
func (c *Corpus) Add(p Part) {
	for k, lines := range p.Lines {
		c.AddLines(k, lines)
	}
	for _, doc := range p.Documents {
		c.AddDocument(doc)
	}
	c.AddGlossary(p.Glossary)
}

// AddLines stores the lines of a source; chapters refer to them by their
// LinesKey and their Start and End line.
func (c *Corpus) AddLines(key string, lines []string) {
	c.lines[key] = lines
}

// AddDocument appends doc, with a numeric suffix added to its id if the id is
// already taken.
func (c *Corpus) AddDocument(doc Document) {
	doc.ID = UniqueID(c.ids, doc.ID)
	c.Documents = append(c.Documents, doc)
}

// AddGlossary merges entries into the corpus glossary. The guides share their
// glossary, so the first definition of a term wins.
func (c *Corpus) AddGlossary(entries []GlossaryEntry) {
	for _, e := range entries {
		if _, ok := c.Glossary[strings.ToLower(e.Term)]; !ok {
			c.Glossary[strings.ToLower(e.Term)] = e
		}
	}
}

// term looks up a glossary entry by term, case insensitive.
func (c *Corpus) term(term string) *GlossaryEntry {
	e, ok := c.Glossary[strings.ToLower(term)]
	if !ok {
		return nil
	}
	return &e
}

// Finish compiles the glossary matchers and builds the document frequencies
// used by search and the index of commands used by FindCommand. Which glossary
// terms a chapter mentions is computed on demand, when the chapter is served.
func (c *Corpus) Finish() {
	_ = c.FinishContext(context.Background())
}

// FinishContext is Finish, but stops and returns ctx.Err() once ctx is done.
// The corpus must not be used then.
func (c *Corpus) FinishContext(ctx context.Context) error {
	for term := range c.Glossary {
		e := c.Glossary[term]
		e.match = glossaryMatchers(e.Term)
		e.needles = glossaryNeedles(e.Term)
		c.Glossary[term] = e
	}
	c.total = 0
	c.df = map[string]int{}
	c.commands = nil
	c.xrefIndex = map[string][]xrefLoc{}
	c.termDocs = map[string][]string{}
	chapterTerms, err := c.chapterTerms(ctx)
	if err != nil {
		return err
	}
	for d := range c.Documents {
		doc := &c.Documents[d]
		seenTerms := map[string]bool{}
		for i := range doc.Chapters {
			c.total++
			ch := &doc.Chapters[i]
			for _, term := range chapterTerms[d][i] {
				seenTerms[term] = true
			}
			// The chapter id navigates to the whole chapter.
			c.xrefIndex[ch.ID] = append(c.xrefIndex[ch.ID], xrefLoc{docID: doc.ID, chapterID: ch.ID, title: ch.Title, scope: "chapter"})
			// Each section id navigates to that section within the chapter.
			for _, s := range ch.Sections {
				if s.ID == "" {
					continue
				}
				c.xrefIndex[s.ID] = append(c.xrefIndex[s.ID], xrefLoc{docID: doc.ID, chapterID: ch.ID, sectionID: s.ID, title: s.Title, scope: "section"})
			}
			for _, cmd := range ch.Commands {
				c.commands = append(c.commands, CommandHit{Command: cmd, DocID: doc.ID, ChapterID: ch.ID, Title: ch.Title})
			}
			seen := map[string]bool{}
			for _, w := range words(ch.Title + " " + c.Text(ch)) {
				if !seen[w] {
					seen[w] = true
					c.df[w]++
				}
			}
		}
		for term := range seenTerms {
			c.termDocs[term] = append(c.termDocs[term], doc.ID)
		}
	}
	return nil
}

// chapterTerms returns termsIn for the prose of every chapter, indexed by
// document and chapter. Matching the glossary is the slow part of Finish, so
// the chapters are spread over all CPUs. It stops once ctx is done.
func (c *Corpus) chapterTerms(ctx context.Context) ([][][]string, error) {
	type job struct{ doc, chapter int }
	out := make([][][]string, len(c.Documents))
	jobs := make(chan job)
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for j := range jobs {
				out[j.doc][j.chapter] = c.termsIn(c.Documents[j.doc].Chapters[j.chapter].Prose)
			}
		})
	}
	for d := range c.Documents {
		out[d] = make([][]string, len(c.Documents[d].Chapters))
	}
queue:
	for d := range c.Documents {
		for i := range c.Documents[d].Chapters {
			select {
			case jobs <- job{d, i}:
			case <-ctx.Done():
				break queue
			}
		}
	}
	close(jobs)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// XrefTargets resolves the chapter's cross references against the whole corpus.
// Targets found in any document are marked Resolved with the document, chapter
// and section id to navigate to, preferring the chapter's own document when the
// linkend resolves in more than one (e.g. the same book built for several
// products), and with the docs:// URI to read the target. Linkends with no
// navigable target are kept with Resolved false, so a dead reference is
// reported instead of silently dropped. Results are in the order the chapter
// references them.
func (c *Corpus) XrefTargets(docID string, ch *Chapter) []XrefTarget {
	out := make([]XrefTarget, 0, len(ch.Xrefs))
	seen := map[string]bool{}
	for _, linkend := range ch.Xrefs {
		if seen[linkend] {
			continue
		}
		seen[linkend] = true
		t := XrefTarget{Linkend: linkend}
		if loc := c.locate(docID, linkend); loc != nil {
			t.Resolved = true
			t.Text = loc.title
			t.DocID = loc.docID
			t.ChapterID = loc.chapterID
			t.SectionID = loc.sectionID
			t.Title = loc.title
			t.Scope = loc.scope
			t.URI = "docs://" + loc.docID + "/" + loc.chapterID
			if loc.sectionID != "" {
				t.URI += "#" + loc.sectionID
			}
		}
		out = append(out, t)
	}
	return out
}

// locate returns the navigable target of linkend, preferring a location in
// docID when there is one, or nil if the linkend resolves nowhere.
func (c *Corpus) locate(docID, linkend string) *xrefLoc {
	locs := c.xrefIndex[linkend]
	for i := range locs {
		if locs[i].docID == docID {
			return &locs[i]
		}
	}
	if len(locs) > 0 {
		return &locs[0]
	}
	return nil
}

var reAliasSplit = regexp.MustCompile(`\s*(?:,|\(|\))\s*`)

// aliases splits a glossary term into the names it can appear under:
// "CIB (cluster information base)" -> "CIB", "cluster information base" and
// "active/active, active/passive" -> "active/active", "active/passive".
func aliases(term string) []string {
	var out []string
	for _, a := range reAliasSplit.Split(term, -1) {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// glossaryMatchers builds one regexp per alias. Matches are on word
// boundaries, allow a plural "s"/"es" and treat a blank as blank or hyphen
// ("split brain" matches "split-brain"). Single words with capitals after the
// first letter (CIB, DC, QDevice, ReaR) are case sensitive, so that "DC" does
// not match "dc" and "ReaR" not "rear"; everything else is case insensitive.
func glossaryMatchers(term string) []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, a := range aliases(term) {
		parts := strings.Fields(a)
		for i, p := range parts {
			parts[i] = regexp.QuoteMeta(p)
		}
		flags := "(?i)"
		if len(parts) == 1 && strings.ToLower(a[1:]) != a[1:] {
			flags = ""
		}
		out = append(out, regexp.MustCompile(flags+`(?:^|[^\pL\pN_])`+strings.Join(parts, `[\s-]+`)+`(?:e?s)?(?:[^\pL\pN_]|$)`))
	}
	return out
}

// glossaryNeedles returns the lower case first word of every alias, which a
// text must contain for the corresponding matcher to match. Checking for it
// first saves running the (slow) matchers on most texts.
func glossaryNeedles(term string) []string {
	var out []string
	for _, a := range aliases(term) {
		out = append(out, strings.ToLower(strings.Fields(a)[0]))
	}
	return out
}

// termsIn returns the glossary terms mentioned in text, in term order.
func (c *Corpus) termsIn(text string) []string {
	var out []string
	lower := strings.ToLower(text)
	for _, term := range c.sortedGlossary() {
		e := c.Glossary[term]
		for i, re := range e.match {
			if i < len(e.needles) && !strings.Contains(lower, e.needles[i]) {
				continue
			}
			if re.MatchString(text) {
				out = append(out, e.Term)
				break
			}
		}
	}
	return out
}

// GlossaryForChapter returns the glossary entries mentioned in the chapter's
// prose, in term order.
func (c *Corpus) GlossaryForChapter(ch *Chapter) []GlossaryEntry {
	return c.GlossaryFor(c.termsIn(ch.Prose))
}

// GlossaryForText returns the definitions of all glossary terms mentioned in
// prose, e.g. the Prose of a single section.
func (c *Corpus) GlossaryForText(prose string) []GlossaryEntry {
	return c.GlossaryFor(c.termsIn(prose))
}

// DocsUsing returns the ids of the documents whose chapters mention term, in
// document order. An empty list means no document uses the term.
func (c *Corpus) DocsUsing(term string) []string {
	return c.termDocs[term]
}

// sortedGlossary returns the glossary keys, sorted, so that lookups and
// results come out in a deterministic order.
func (c *Corpus) sortedGlossary() []string {
	keys := make([]string, 0, len(c.Glossary))
	for k := range c.Glossary {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Document returns the document with the given id, or nil.
func (c *Corpus) Document(id string) *Document {
	for i := range c.Documents {
		if c.Documents[i].ID == id {
			return &c.Documents[i]
		}
	}
	return nil
}

// Chapter returns the chapter with the given id, or nil.
func (d *Document) Chapter(id string) *Chapter {
	for i := range d.Chapters {
		if d.Chapters[i].ID == id {
			return &d.Chapters[i]
		}
	}
	return nil
}

// Text returns the markdown of the chapter.
func (c *Corpus) Text(ch *Chapter) string {
	lines := c.lines[ch.LinesKey]
	start, end := int(ch.Start)-1, min(int(ch.End), len(lines))
	if start < 0 || start >= end {
		return ""
	}
	return strings.Join(lines[start:end], "\n")
}

// Matches reports whether the document applies to product and version. An empty
// selector matches everything.
func (d *Document) Matches(product, version string) bool {
	if product != "" {
		p := strings.ToLower(product)
		if !strings.Contains(strings.ToLower(d.Distro.Name), p) &&
			!strings.Contains(strings.ToLower(d.Product.Name), p) {
			return false
		}
	}
	return version == "" || slices.Contains(d.Distro.Versions, version)
}

func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '_' && r != '-'
	})
}

// SearchHit is one ranked search result.
type SearchHit struct {
	DocID     string  `json:"doc_id"`
	ChapterID string  `json:"chapter_id"`
	Document  string  `json:"document"`
	Title     string  `json:"chapter_title"`
	Summary   string  `json:"summary,omitempty"`
	Snippet   string  `json:"snippet,omitempty"`
	Score     float64 `json:"score"`
}

// Search ranks chapters for query, optionally filtered by product and version,
// keeping at most limit hits (0 = no limit). If docIDs is non-empty, only the
// documents with those ids are searched; otherwise the whole corpus is searched.
//
// scope restricts the search to part of a chapter: "all" (the default)
// searches title, summary and full text, "title" only the chapter title and
// "summary" only the chapter summary.
//
// By default the query is split into words and each word is scored against
// every chapter. A word matches corpus words within fuzzy edits of it (fuzzy
// 0 = exact only, 1 = a single typo, 2 = two). Chapters are ranked by the
// tf-idf of the matched words; an exact hit in the title or summary outweighs
// a hit in the body; and chapters matching all of the query words rank above
// those matching only some.
//
// If regex is set, the query is instead a regular expression (RE2 syntax)
// matched against each chapter's title, summary and text (as restricted by
// scope), and the matching chapters are returned in document order.
func (c *Corpus) Search(query, product, version, scope string, limit, fuzzy int, regex bool, docIDs []string) []SearchHit {
	if fuzzy < 0 {
		fuzzy = 0
	}
	if scope == "" {
		scope = "all"
	}
	if regex {
		return c.searchRegex(query, product, version, scope, limit, docIDs)
	}
	return c.searchWords(query, product, version, scope, limit, fuzzy, docIDs)
}

// docIn reports whether doc is part of the search, i.e. its id is in docIDs if
// that list is non-empty, and everything is in otherwise.
func docIn(docIDs []string, id string) bool {
	return len(docIDs) == 0 || slices.Contains(docIDs, id)
}

// searchWords scores each chapter that passes the product/version filter by
// how well the words of query match it, and returns them best first. With
// scope "title" or "summary" only the chapter title or summary is searched,
// and the hit snippet is taken from that field instead of the body.
func (c *Corpus) searchWords(query, product, version, scope string, limit, fuzzy int, docIDs []string) []SearchHit {
	q := words(query)
	if len(q) == 0 {
		return nil
	}
	var hits []SearchHit
	for d := range c.Documents {
		doc := &c.Documents[d]
		if !doc.Matches(product, version) || !docIn(docIDs, doc.ID) {
			continue
		}
		for i := range doc.Chapters {
			ch := &doc.Chapters[i]
			raw := c.Text(ch)
			body, title, summary := words(raw), words(ch.Title), words(ch.Summary)
			switch scope {
			case "title":
				body, summary = nil, nil
			case "summary":
				body, title = nil, nil
			}
			score, matched := c.chapterScore(body, title, summary, q, fuzzy)
			if matched > 0 {
				hits = append(hits, newSearchHit(doc, ch, raw, scope, q, score))
			}
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

// chapterScore returns the tf-idf score of a chapter for the query words q and
// the number of those words it matched. The total is scaled by the fraction of
// query words matched, so a chapter containing all of them ranks above one
// containing only some.
func (c *Corpus) chapterScore(text, title, summary []string, q []string, fuzzy int) (score float64, matched int) {
	for _, w := range q {
		s := c.wordScore(text, title, summary, w, fuzzy)
		if s > 0 {
			matched++
		}
		score += s
	}
	if matched > 0 {
		score *= float64(matched) / float64(len(q))
	}
	return score, matched
}

// wordScore is the tf-idf contribution of one query word w: idf(w) times the
// log of the number of (fuzzy) matches of w in the chapter text, with an exact
// match in the title counted three times and in the summary counted once.
func (c *Corpus) wordScore(text, title, summary []string, w string, fuzzy int) float64 {
	idf := math.Log(1 + float64(c.total)/float64(1+c.df[w]))
	tf := math.Log(1 + float64(fuzzyCount(text, w, fuzzy)))
	return (tf + 3*float64(count(title, w)) + float64(count(summary, w))) * idf
}

// newSearchHit assembles the hit for chapter ch of document doc. With scope
// "title" or "summary" the snippet is taken from that field of the chapter
// instead of the body, since that is all the search looked at.
func newSearchHit(doc *Document, ch *Chapter, raw, scope string, q []string, score float64) SearchHit {
	return SearchHit{
		DocID: doc.ID, ChapterID: ch.ID, Document: doc.Title, Title: ch.Title,
		Summary: ch.Summary, Snippet: scopeSnippet(raw, ch, scope, q), Score: math.Round(score*100) / 100,
	}
}

// scopeSnippet returns the snippet for a hit: the matching line of the body,
// or the chapter's title or summary when the search was scoped to them.
func scopeSnippet(raw string, ch *Chapter, scope string, q []string) string {
	switch scope {
	case "title":
		return ch.Title
	case "summary":
		return ch.Summary
	}
	return snippet(raw, q)
}

// searchRegex matches the regular expression query against each chapter's
// title, summary and text (as restricted by scope) and returns the hits in
// document order. An invalid pattern yields no hits.
func (c *Corpus) searchRegex(query, product, version, scope string, limit int, docIDs []string) []SearchHit {
	re, err := regexp.Compile(query)
	if err != nil {
		return nil
	}
	var hits []SearchHit
	for d := range c.Documents {
		doc := &c.Documents[d]
		if !doc.Matches(product, version) || !docIn(docIDs, doc.ID) {
			continue
		}
		for i := range doc.Chapters {
			ch := &doc.Chapters[i]
			raw := c.Text(ch)
			if (scope != "summary" && re.MatchString(ch.Title)) ||
				(scope != "title" && re.MatchString(ch.Summary)) ||
				(scope == "all" && re.MatchString(raw)) {
				hits = append(hits, newSearchHit(doc, ch, raw, scope, words(query), 0))
			}
			if limit > 0 && len(hits) >= limit {
				return hits
			}
		}
	}
	return hits
}

// fuzzyCount counts the words within fuzzy edits of w. A distance of 0 counts
// only exact matches (the same as the word frequency), 1 also a single
// character typo, 2 also two.
func fuzzyCount(text []string, w string, fuzzy int) int {
	n := 0
	for _, v := range text {
		if edlib.LevenshteinDistance(w, v) <= fuzzy {
			n++
		}
	}
	return n
}

func count(list []string, s string) int {
	n := 0
	for _, v := range list {
		if v == s {
			n++
		}
	}
	return n
}

// snippet returns the line of text containing the most query words, skipping
// the heading.
func snippet(text string, q []string) string {
	best, bestN := "", 0
	for i, ln := range strings.Split(text, "\n") {
		if i == 0 {
			continue
		}
		ws := words(ln)
		n := 0
		for _, w := range q {
			if count(ws, w) > 0 {
				n++
			}
		}
		if n > bestN {
			best, bestN = strings.TrimSpace(ln), n
		}
	}
	if r := []rune(best); len(r) > 240 {
		best = string(r[:240]) + "…"
	}
	return best
}

// CommandHit locates a shell command within a chapter.
type CommandHit struct {
	Command   string `json:"command"`
	DocID     string `json:"doc_id"`
	ChapterID string `json:"chapter_id"`
	Title     string `json:"chapter_title"`
}

// FindCommand returns the commands that contain every word of pattern, case
// insensitive. If docIDs is non-empty, only the documents with those ids are
// searched; otherwise the whole corpus is searched.
func (c *Corpus) FindCommand(pattern string, docIDs []string) []CommandHit {
	q := strings.Fields(strings.ToLower(pattern))
	var out []CommandHit
cmds:
	for _, hit := range c.commands {
		if !docIn(docIDs, hit.DocID) {
			continue
		}
		l := strings.ToLower(hit.Command)
		for _, w := range q {
			if !strings.Contains(l, w) {
				continue cmds
			}
		}
		out = append(out, hit)
	}
	return out
}

// DefineTerm looks up a term by its full name or one of its aliases. If
// nothing matches exactly, all terms containing the query are returned. If
// docIDs is non-empty, only terms mentioned in the chapters of the documents
// with those ids are returned; otherwise the whole glossary is searched.
func (c *Corpus) DefineTerm(term string, docIDs []string) []GlossaryEntry {
	t := strings.ToLower(strings.TrimSpace(term))
	inScope := func(e *GlossaryEntry) bool {
		if len(docIDs) == 0 {
			return true
		}
		for i := range c.Documents {
			doc := &c.Documents[i]
			if !docIn(docIDs, doc.ID) {
				continue
			}
			for j := range doc.Chapters {
				if sliceContains(c.termsIn(doc.Chapters[j].Prose), e.Term) {
					return true
				}
			}
		}
		return false
	}
	for _, e := range c.GlossaryEntries() {
		if !inScope(&e) {
			continue
		}
		if strings.ToLower(e.Term) == t {
			return []GlossaryEntry{e}
		}
		for _, a := range aliases(e.Term) {
			if strings.ToLower(a) == t {
				return []GlossaryEntry{e}
			}
		}
	}
	var out []GlossaryEntry
	for _, e := range c.GlossaryEntries() {
		if t == "" || !inScope(&e) {
			continue
		}
		if strings.Contains(strings.ToLower(e.Term), t) {
			out = append(out, e)
		}
	}
	return out
}

// GlossaryEntries returns the glossary entries in term order.
func (c *Corpus) GlossaryEntries() []GlossaryEntry {
	out := make([]GlossaryEntry, 0, len(c.Glossary))
	for _, key := range c.sortedGlossary() {
		out = append(out, c.Glossary[key])
	}
	return out
}

// GlossaryFor returns the glossary entries for the given terms.
func (c *Corpus) GlossaryFor(terms []string) []GlossaryEntry {
	out := []GlossaryEntry{}
	for _, t := range terms {
		if e := c.term(t); e != nil {
			out = append(out, *e)
		}
	}
	return out
}

// sliceContains reports whether list holds s.
func sliceContains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
