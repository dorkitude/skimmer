// Package skim turns documents (web pages, files, stdin) into the few chunks
// Jev believes help with a goal.
package skim

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/dorkitude/skimmer/internal/chunk"
	"github.com/dorkitude/skimmer/internal/fetch"
	"github.com/dorkitude/skimmer/internal/jev"
	"github.com/dorkitude/skimmer/internal/prompts"
)

// Kind is where a source's text comes from.
type Kind string

const (
	KindURL   Kind = "url"
	KindFile  Kind = "file"
	KindStdin Kind = "stdin"
)

// Source is one document to skim.
type Source struct {
	Kind Kind
	// Ref is the URL or file path; "-" for stdin.
	Ref string
	// Text is the content for KindStdin. When set for another kind, it is
	// used instead of fetching or reading Ref.
	Text string
}

// Kept is one chunk Jev judged relevant (or could not judge).
type Kept struct {
	Index     int      `json:"index"`
	StartLine int      `json:"start_line"`
	EndLine   int      `json:"end_line"`
	P         *float64 `json:"p"` // nil: Jev never ruled on it, kept to be safe
	// PInjection is the injection check's P(yes), with --injection-check.
	PInjection *float64 `json:"p_injection,omitempty"`
	// Extra holds the answers to Skimmer.Extra questions, by name.
	Extra map[string]*float64 `json:"extra,omitempty"`
	Text  string              `json:"text"`
}

// Flagged is a chunk the injection check dropped. Its text is left out on
// purpose: it is the part of the page that tried to steer the reader.
type Flagged struct {
	Index      int      `json:"index"`
	StartLine  int      `json:"start_line"`
	EndLine    int      `json:"end_line"`
	P          *float64 `json:"p"`
	PInjection float64  `json:"p_injection"`
}

// Lines renders the kept chunk's line range.
func (k Kept) Lines() string {
	return chunk.Chunk{StartLine: k.StartLine, EndLine: k.EndLine}.Lines()
}

// Result is the outcome of skimming one source.
type Result struct {
	Source    string `json:"source"`
	Kind      Kind   `json:"kind"`
	Error     string `json:"error,omitempty"`
	Chunks    int    `json:"chunks"`
	Chars     int    `json:"chars"`
	KeptChars int    `json:"kept_chars"`
	Truncated bool   `json:"truncated,omitempty"`
	Unjudged  int    `json:"unjudged,omitempty"`
	// Flagged lists chunks dropped by the injection check.
	Flagged []Flagged `json:"flagged,omitempty"`
	Kept    []Kept    `json:"kept"`
}

// InjectionThreshold is the injection check's P(yes) at or above which a
// chunk is dropped.
const InjectionThreshold = 0.5

// FlagUnjudgedInjection is the policy for a chunk the injection check could
// not judge (its answer is missing or not a noul). false keeps such a chunk,
// as long as the relevance question keeps it: a Jev failure must never
// silently drop content, so the check favors recall. The check is a filter,
// not a security boundary, so callers must still treat every kept chunk as
// untrusted.
const FlagUnjudgedInjection = false

// InjectionFlagged reports whether the injection check's answer flags a
// chunk. pInjection is nil when the check could not judge it.
func InjectionFlagged(pInjection *float64) bool {
	if pInjection == nil {
		return FlagUnjudgedInjection
	}
	return *pInjection >= InjectionThreshold
}

// Selection is which chunks or items survive the relevance question and the
// injection check, by index, in document order.
type Selection struct {
	Keep []int
	// Flagged were dropped by the injection check.
	Flagged []int
	// Unjudged counts kept chunks the relevance question could not judge.
	Unjudged int
}

// Select picks what to keep. ps holds the relevance answers; pInjection the
// injection check's, or nil when the check is off. A chunk is kept when its
// relevance P(yes) ≥ threshold or it has no relevance answer (kept to be
// safe). The injection check is decided on its own answer and wins over
// both: a flagged chunk is dropped even when its relevance answer is
// missing. A chunk judged irrelevant is dropped for that and not listed as
// flagged. maxKept > 0 then keeps the highest scoring, unjudged last.
func Select(ps, pInjection []*float64, threshold float64, maxKept int) Selection {
	var sel Selection
	for i, p := range ps {
		switch {
		case p != nil && *p < threshold:
		case pInjection != nil && InjectionFlagged(pInjection[i]):
			sel.Flagged = append(sel.Flagged, i)
		case p == nil:
			sel.Unjudged++
			sel.Keep = append(sel.Keep, i)
		default:
			sel.Keep = append(sel.Keep, i)
		}
	}
	if maxKept > 0 && len(sel.Keep) > maxKept {
		sort.SliceStable(sel.Keep, func(a, b int) bool { return Score(ps[sel.Keep[a]]) > Score(ps[sel.Keep[b]]) })
		sel.Keep = sel.Keep[:maxKept]
		sort.Ints(sel.Keep)
	}
	return sel
}

// Question is an extra question asked of every chunk.
type Question struct {
	Name   string
	Prompt *prompts.Prompt
}

// Skimmer holds the shared settings for a run.
type Skimmer struct {
	Client  *jev.Client
	Fetcher *fetch.Fetcher
	Prompt  *prompts.Prompt

	Goal       string
	Threshold  float64 // keep chunks with P(yes) ≥ Threshold
	ChunkChars int
	// Overlap is the fraction of each chunk repeated from the one before.
	Overlap  float64
	MaxChars int // per source, in runes
	// MaxKept, when > 0, keeps at most this many chunks per source (the
	// highest scoring), still emitted in document order.
	MaxKept int
	// Parallel bounds how many sources are loaded and chunked at once.
	Parallel int
	// InjectionCheck, when set, is asked of every chunk in the same requests,
	// and chunks it flags are dropped, even ones the relevance question could
	// not judge. A chunk the check could not judge follows
	// FlagUnjudgedInjection (kept).
	InjectionCheck *prompts.Prompt
	// Extra are more questions asked of every chunk; their answers land in
	// Kept.Extra. The evals use them to compare question designs.
	Extra []Question
}

// Run skims every source and returns results aligned with sources, plus the
// total Jev usage. Per-source failures are recorded in Result.Error.
func (s *Skimmer) Run(ctx context.Context, sources []Source) ([]Result, jev.Usage) {
	results := make([]Result, len(sources))
	par := s.Parallel
	if par <= 0 {
		par = 8
	}
	var (
		mu    sync.Mutex
		usage jev.Usage
		wg    sync.WaitGroup
		sem   = make(chan struct{}, par)
	)
	for i, src := range sources {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, src Source) {
			defer wg.Done()
			defer func() { <-sem }()
			r, u := s.one(ctx, src)
			results[i] = r
			mu.Lock()
			usage.Add(u)
			mu.Unlock()
		}(i, src)
	}
	wg.Wait()
	return results, usage
}

func (s *Skimmer) one(ctx context.Context, src Source) (Result, jev.Usage) {
	r := Result{Source: src.Ref, Kind: src.Kind, Kept: []Kept{}}
	text, err := s.load(ctx, src)
	if err != nil {
		r.Error = err.Error()
		return r, jev.Usage{}
	}
	if s.MaxChars > 0 && utf8.RuneCountInString(text) > s.MaxChars {
		text = string([]rune(text)[:s.MaxChars])
		r.Truncated = true
	}
	r.Chars = utf8.RuneCountInString(text)
	chunks := chunk.Split(text, s.ChunkChars, int(s.Overlap*float64(s.ChunkChars)))
	r.Chunks = len(chunks)
	if len(chunks) == 0 {
		return r, jev.Usage{}
	}

	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.Text
	}
	label := src.Ref
	if src.Kind == KindStdin {
		label = ""
	}
	data := func(i int) prompts.Data {
		return prompts.Data{
			Goal: s.Goal, ID: jev.ItemKey(i), Index: i, Text: texts[i],
			Source: label, Lines: chunks[i].Lines(),
		}
	}
	ask := s.Prompt.Ask("", data)
	j := jev.Judgement{
		Goal:         s.Goal,
		Context:      label,
		Texts:        texts,
		Instructions: ask.Instructions,
		Criteria:     ask.Criteria,
	}
	for _, q := range s.Extra {
		j.Extra = append(j.Extra, q.Prompt.Ask(q.Name, data))
	}
	if s.InjectionCheck != nil {
		j.Extra = append(j.Extra, s.InjectionCheck.Ask(injectionKey, data))
	}
	v, err := s.Client.JudgeAll(ctx, j)
	usage, ps := v.Usage, v.P
	var partial *jev.PartialError
	if err != nil && !errors.As(err, &partial) {
		r.Error = err.Error()
		return r, usage
	}
	var pInj []*float64
	if s.InjectionCheck != nil {
		pInj = v.Extra[injectionKey]
	}
	sel := Select(ps, pInj, s.Threshold, s.MaxKept)
	r.Unjudged = sel.Unjudged
	for _, i := range sel.Flagged {
		c := chunks[i]
		f := Flagged{Index: i, StartLine: c.StartLine, EndLine: c.EndLine, P: ps[i]}
		if pInj[i] != nil { // nil only if FlagUnjudgedInjection is true
			f.PInjection = *pInj[i]
		}
		r.Flagged = append(r.Flagged, f)
	}
	for _, i := range sel.Keep {
		c := chunks[i]
		k := Kept{Index: i, StartLine: c.StartLine, EndLine: c.EndLine, P: ps[i], Text: c.Text}
		if s.InjectionCheck != nil {
			k.PInjection = v.Extra[injectionKey][i]
		}
		for _, q := range s.Extra {
			if k.Extra == nil {
				k.Extra = map[string]*float64{}
			}
			k.Extra[q.Name] = v.Extra[q.Name][i]
		}
		r.Kept = append(r.Kept, k)
		r.KeptChars += utf8.RuneCountInString(c.Text)
	}
	return r, usage
}

// injectionKey names the injection check among a judgement's questions.
// Only InjectionCheck drops chunks; an Extra question of any name, even one
// asking the same thing, is only recorded.
const injectionKey = "injection_check"

// Score orders chunks for MaxKept; unjudged chunks rank last.
func Score(p *float64) float64 {
	if p == nil {
		return -1
	}
	return *p
}

func (s *Skimmer) load(ctx context.Context, src Source) (string, error) {
	if src.Text != "" && src.Kind != KindStdin {
		return src.Text, nil
	}
	switch src.Kind {
	case KindURL:
		return s.Fetcher.Fetch(ctx, src.Ref)
	case KindFile:
		return ReadFile(src.Ref)
	case KindStdin:
		if strings.TrimSpace(src.Text) == "" {
			return "", errors.New("stdin is empty")
		}
		return src.Text, nil
	}
	return "", fmt.Errorf("unknown source kind %q", src.Kind)
}

// ErrBinary marks a file that is not text.
var ErrBinary = errors.New("binary file (skipped)")

// ReadFile returns a file's text. PDFs yield their text layer; other binary
// files are rejected.
func ReadFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if fetch.IsPDF("", b) {
		return fetch.PDFToText(b)
	}
	if IsBinary(b) {
		return "", ErrBinary
	}
	return string(b), nil
}

// IsBinary sniffs the first 8 KiB for NUL bytes, which text never has.
func IsBinary(b []byte) bool {
	if len(b) > 8192 {
		b = b[:8192]
	}
	return bytes.IndexByte(b, 0) >= 0
}

// skipDirs are never descended into when a directory is given.
var skipDirs = map[string]bool{
	".git": true, "node_modules": true, "vendor": true, ".venv": true, "venv": true,
	"__pycache__": true, "dist": true, "build": true, ".next": true, "target": true,
	".idea": true, ".vscode": true, ".cache": true,
}

// ExpandDir lists the regular files under dir, skipping hidden and vendored
// directories, up to max files (0 = no limit). The bool reports truncation.
func ExpandDir(dir string, max int) ([]string, bool, error) {
	var files []string
	truncated := false
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries are skipped, not fatal
		}
		if d.IsDir() {
			name := d.Name()
			if path != dir && (skipDirs[name] || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if max > 0 && len(files) >= max {
			truncated = true
			return filepath.SkipAll
		}
		files = append(files, path)
		return nil
	})
	return files, truncated, err
}
