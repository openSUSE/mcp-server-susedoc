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
	"unicode/utf8"

	"github.com/hbollon/go-edlib"
)

// Corpus is the set of all parsed documents together with the merged glossary.
// The markdown of the chapters is not kept on the heap: chapters loaded from a
// dump file refer to their dump file, whose text is read when the chapter is
// served, and chapters parsed from sources are kept in a text store (see
// textStore); search runs on an inverted index built by Finish, so it does not
// need the text.
type Corpus struct {
	Documents []Document               `json:"documents" yaml:"documents"`
	Glossary  map[string]GlossaryEntry `json:"glossary" yaml:"glossary"` // key: lower case term

	texts     *textStore           // the markdown of the chapters parsed from sources, see Text
	termDocs  map[string][]string  // glossary term -> ids of documents that use it
	ids       map[string]int       // document ids handed out, see AddDocument
	keys      []string             // sorted glossary keys, see Finish
	total     int                  // number of chapters
	chapters  []chapterLoc         // every chapter, in document order, see posting
	index     map[string]wordIndex // word -> the chapters it occurs in, for search
	bigTF     map[bigTF]uint32     // term frequencies too big for a posting
	commands  []CommandHit         // every command of every chapter, see FindCommand
	xrefIndex map[string][]xrefLoc // navigable targets of every xml:id, see Finish
}

// chapterLoc is the position of a chapter in Corpus.Documents.
type chapterLoc struct{ doc, chapter int32 }

// wordIndex is the search index of one word: the chapters it occurs in and
// its document frequency, the number of chapters it occurs in the title or
// text of (and not just in the summary).
type wordIndex struct {
	postings []posting
	df       int32
}

// posting is how often a word occurs in one chapter, in its text (including
// the heading), title and summary. chapter indexes Corpus.chapters. It is
// kept small, as there is one for every distinct word of every chapter: a tf
// of math.MaxUint16 means the real one is in Corpus.bigTF, title and summary
// are saturated.
type posting struct {
	chapter        int32
	tf             uint16
	title, summary uint8
}

// bigTF is the key of a term frequency that does not fit in a posting.
type bigTF struct {
	word    string
	chapter int32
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
	Lines     map[string][]string // source lines the chapters refer to, see Corpus.Add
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

// NewCorpus returns an empty corpus for a parser to fill. Finish must be
// called once it is complete.
func NewCorpus() *Corpus {
	return &Corpus{
		Documents: []Document{}, Glossary: map[string]GlossaryEntry{},
		texts: &textStore{}, ids: map[string]int{},
	}
}

// Close releases the chapter text kept in memory. The corpus must not be used
// after.
func (c *Corpus) Close() error {
	return c.texts.close()
}

// Add merges the documents, glossary and lines of p into the corpus. The
// lines are moved to the text store along with the chapters referring to
// them and are not kept, so the documents of p must not refer to lines of
// another part, and p.Lines can be dropped by the caller.
func (c *Corpus) Add(p Part) {
	for _, doc := range p.Documents {
		c.AddDocument(doc, p.Lines)
	}
	c.AddGlossary(p.Glossary)
}

// AddDocument appends doc, with a numeric suffix added to its id if the id is
// already taken. The text of its chapters whose LinesKey is in lines is moved
// to the text store.
func (c *Corpus) AddDocument(doc Document, lines map[string][]string) {
	doc.ID = UniqueID(c.ids, doc.ID)
	doc.Chapters = slices.Clone(doc.Chapters) // the chapters get their text set
	for i := range doc.Chapters {
		c.storeText(&doc.Chapters[i], lines)
	}
	c.Documents = append(c.Documents, doc)
}

// storeText moves the text of ch from its source lines to the text store, if
// it is not stored yet and its lines are in lines.
func (c *Corpus) storeText(ch *Chapter, lines map[string][]string) {
	if ch.text.set {
		return
	}
	if src, ok := lines[ch.LinesKey]; ok {
		ch.text = c.texts.memRef(linesText(src, ch.Start, ch.End))
	}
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

// Finish matches the glossary against the prose of every chapter and drops the
// prose, and builds the search index and the index of commands used by
// FindCommand.
//
// The glossary is matched against a chapter only once: Finish can be called
// again after adding more documents, but glossary entries added in between are
// not matched against the chapters finished before.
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
	c.keys = c.sortedGlossary()
	c.total = 0
	c.chapters = nil
	c.index = map[string]wordIndex{}
	c.bigTF = map[bigTF]uint32{}
	c.commands = nil
	c.xrefIndex = map[string][]xrefLoc{}
	c.termDocs = map[string][]string{}
	if err := c.chapterTerms(ctx); err != nil {
		return err
	}
	for d := range c.Documents {
		doc := &c.Documents[d]
		seenTerms := map[string]bool{}
		for i := range doc.Chapters {
			c.total++
			ch := &doc.Chapters[i]
			for _, term := range ch.terms {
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
			c.indexChapter(d, i)
		}
		for term := range seenTerms {
			c.termDocs[term] = append(c.termDocs[term], doc.ID)
		}
	}
	c.compactIndex()
	return nil
}

// indexChapter adds chapter i of document d to the search index.
func (c *Corpus) indexChapter(d, i int) {
	ch := &c.Documents[d].Chapters[i]
	idx := int32(len(c.chapters))
	c.chapters = append(c.chapters, chapterLoc{int32(d), int32(i)})
	body, title, summary := wordCounts(words(c.Text(ch))), wordCounts(words(ch.Title)), wordCounts(words(ch.Summary))
	add := func(w string) {
		e, ok := c.index[w]
		if !ok {
			// w is a substring of the chapter text, which the key would
			// keep alive otherwise
			w = strings.Clone(w)
		}
		if n := len(e.postings); n > 0 && e.postings[n-1].chapter == idx {
			return // already added for this chapter
		}
		p := posting{
			chapter: idx, tf: uint16(min(body[w], math.MaxUint16)),
			title: uint8(min(title[w], math.MaxUint8)), summary: uint8(min(summary[w], math.MaxUint8)),
		}
		if p.tf == math.MaxUint16 {
			c.bigTF[bigTF{w, idx}] = uint32(body[w])
		}
		e.postings = append(e.postings, p)
		if body[w] > 0 || title[w] > 0 {
			e.df++
		}
		c.index[w] = e
	}
	for w := range body {
		add(w)
	}
	for w := range title {
		add(w)
	}
	for w := range summary {
		add(w)
	}
}

// compactIndex moves all postings to one array of the exact size, dropping
// the spare capacity the posting lists grew while the index was built.
func (c *Corpus) compactIndex() {
	n := 0
	for _, e := range c.index {
		n += len(e.postings)
	}
	all := make([]posting, 0, n)
	for w, e := range c.index {
		start := len(all)
		all = append(all, e.postings...)
		e.postings = all[start:len(all):len(all)]
		c.index[w] = e
	}
}

// tf returns the term frequency of posting p of word w.
func (c *Corpus) tf(w string, p posting) int {
	if p.tf == math.MaxUint16 {
		return int(c.bigTF[bigTF{w, p.chapter}])
	}
	return int(p.tf)
}

// wordCounts returns how often each word occurs in ws.
func wordCounts(ws []string) map[string]int {
	out := make(map[string]int, len(ws))
	for _, w := range ws {
		out[w]++
	}
	return out
}

// chapterTerms sets the glossary terms of every chapter that does not have
// them yet, see termsIn, and drops its prose. Matching the glossary is the
// slow part of Finish, so the chapters are spread over all CPUs. It stops once
// ctx is done.
func (c *Corpus) chapterTerms(ctx context.Context) error {
	type job struct{ doc, chapter int }
	jobs := make(chan job)
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for j := range jobs {
				ch := &c.Documents[j.doc].Chapters[j.chapter]
				ch.terms, ch.termsDone, ch.Prose = c.termsIn(ch.Prose), true, ""
			}
		})
	}
queue:
	for d := range c.Documents {
		for i := range c.Documents[d].Chapters {
			if c.Documents[d].Chapters[i].termsDone {
				continue
			}
			select {
			case jobs <- job{d, i}:
			case <-ctx.Done():
				break queue
			}
		}
	}
	close(jobs)
	wg.Wait()
	return ctx.Err()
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
	keys := c.keys
	if keys == nil {
		keys = c.sortedGlossary()
	}
	for _, term := range keys {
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
	return c.GlossaryFor(c.chapterTermsOf(ch))
}

// chapterTermsOf returns the glossary terms the chapter's prose mentions, as
// set by Finish, or matched now for a chapter Finish did not see.
func (c *Corpus) chapterTermsOf(ch *Chapter) []string {
	if ch.termsDone {
		return ch.terms
	}
	return c.termsIn(ch.Prose)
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

// Text returns the markdown of the chapter, read from where its text is kept.
// It is "" for a chapter whose text is not stored.
func (c *Corpus) Text(ch *Chapter) string {
	if ch.text.set {
		return c.texts.get(ch.text)
	}
	return ""
}

// linesText joins the source lines src from the start to the end line, both
// 1-based with end used as the exclusive Go slice bound; see Chapter.Start and
// Chapter.End.
func linesText(src []string, start, end uint) string {
	s, e := int(start)-1, min(int(end), len(src))
	if s < 0 || s >= e {
		return ""
	}
	return strings.Join(src[s:e], "\n")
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
// how well the words of query match it, and returns them best first. The
// scores are taken from the search index; only the text of the hits returned
// is read, for their snippet. With scope "title" or "summary" only the chapter
// title or summary is searched, and the hit snippet is taken from that field
// instead of the body.
//
// A chapter's score is the sum of the tf-idf contributions of the query words,
// see wordHits: idf(w) times the log of the number of (fuzzy) matches of w in
// the chapter text, with an exact match in the title counted three times and
// in the summary counted once. The total is scaled by the fraction of query
// words matched, so a chapter containing all of them ranks above one
// containing only some.
func (c *Corpus) searchWords(query, product, version, scope string, limit, fuzzy int, docIDs []string) []SearchHit {
	q := words(query)
	if len(q) == 0 {
		return nil
	}
	type acc struct {
		score   float64
		matched int
	}
	accs := map[int32]*acc{}
	for _, w := range q {
		idf := math.Log(1 + float64(c.total)/float64(1+c.index[w].df))
		for chapter, h := range c.wordHits(w, scope, fuzzy) {
			s := (math.Log(1+float64(h.tf)) + 3*float64(h.title) + float64(h.summary)) * idf
			a := accs[chapter]
			if a == nil {
				a = &acc{}
				accs[chapter] = a
			}
			if s > 0 {
				a.matched++
			}
			a.score += s
		}
	}
	type scored struct {
		loc   chapterLoc
		score float64
	}
	var found []scored
	inDoc := map[int32]bool{}
	// in chapter order, which is document order, so equal scores keep it
	for _, chapter := range slices.Sorted(maps.Keys(accs)) {
		a := accs[chapter]
		if a.matched == 0 {
			continue
		}
		loc := c.chapters[chapter]
		ok, seen := inDoc[loc.doc]
		if !seen {
			doc := &c.Documents[loc.doc]
			ok = doc.Matches(product, version) && docIn(docIDs, doc.ID)
			inDoc[loc.doc] = ok
		}
		if !ok {
			continue
		}
		score := a.score * (float64(a.matched) / float64(len(q)))
		found = append(found, scored{loc, math.Round(score*100) / 100})
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].score > found[j].score })
	if limit > 0 && len(found) > limit {
		found = found[:limit]
	}
	var hits []SearchHit
	for _, f := range found {
		doc := &c.Documents[f.loc.doc]
		ch := &doc.Chapters[f.loc.chapter]
		raw := ""
		if scope != "title" && scope != "summary" {
			raw = c.Text(ch)
		}
		hits = append(hits, newSearchHit(doc, ch, raw, scope, q, f.score))
	}
	return hits
}

// wordHit is how often a query word matched in a chapter's text, title and
// summary.
type wordHit struct{ tf, title, summary int }

// wordHits returns, by chapter, how often w occurs in the chapters' text,
// title and summary, as far as scope searches them. In the text every word
// within fuzzy edits of w counts (fuzzy 0 = exact only, 1 = a single typo, 2
// = two), in the title and summary only exact matches do.
func (c *Corpus) wordHits(w, scope string, fuzzy int) map[int32]wordHit {
	inTitle, inSummary := scope != "summary", scope != "title"
	inBody := inTitle && inSummary
	out := map[int32]wordHit{}
	for _, p := range c.index[w].postings {
		var h wordHit
		if inBody {
			h.tf = c.tf(w, p)
		}
		if inTitle {
			h.title = int(p.title)
		}
		if inSummary {
			h.summary = int(p.summary)
		}
		if h != (wordHit{}) {
			out[p.chapter] = h
		}
	}
	if !inBody || fuzzy <= 0 {
		return out
	}
	n := utf8.RuneCountInString(w)
	for v, e := range c.index {
		// the difference in length is a lower bound of the distance
		if d := utf8.RuneCountInString(v) - n; v == w || d > fuzzy || d < -fuzzy {
			continue
		}
		if edlib.LevenshteinDistance(w, v) > fuzzy {
			continue
		}
		for _, p := range e.postings {
			if p.tf > 0 {
				h := out[p.chapter]
				h.tf += c.tf(v, p)
				out[p.chapter] = h
			}
		}
	}
	return out
}

// newSearchHit assembles the hit for chapter ch of document doc, with raw the
// chapter text. With scope "title" or "summary" the snippet is taken from that
// field of the chapter instead of the body, since that is all the search
// looked at, and raw is not needed.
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
// document order. An invalid pattern yields no hits. The text of every
// chapter is read from the text store, so this is slower than searchWords.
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
			if (scope != "summary" && re.MatchString(ch.Title)) || (scope != "title" && re.MatchString(ch.Summary)) {
				raw := ""
				if scope != "title" && scope != "summary" {
					raw = c.Text(ch)
				}
				hits = append(hits, newSearchHit(doc, ch, raw, scope, words(query), 0))
			} else if scope == "all" {
				if raw := c.Text(ch); re.MatchString(raw) {
					hits = append(hits, newSearchHit(doc, ch, raw, scope, words(query), 0))
				}
			}
			if limit > 0 && len(hits) >= limit {
				return hits
			}
		}
	}
	return hits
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
// with those ids are returned (see DocsUsing); otherwise the whole glossary is
// searched. Finish must have been called.
func (c *Corpus) DefineTerm(term string, docIDs []string) []GlossaryEntry {
	t := strings.ToLower(strings.TrimSpace(term))
	inScope := func(e *GlossaryEntry) bool {
		if len(docIDs) == 0 {
			return true
		}
		for _, id := range c.termDocs[e.Term] {
			if slices.Contains(docIDs, id) {
				return true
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
