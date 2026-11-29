package main

import (
	"context"
	"html"
	"log"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// notices looks up the full notices with the ADDINFO request, for their
// validity: the departure monitor only has their texts. A notice is cached
// for ttl, also when it's unknown, and for failedTTL when the lookup
// failed. The lookups of one response run in parallel, with a short
// timeout, so that the response stays well within bvgdisp's 20 s.
type notices struct {
	efa       *efaClient
	cache     *ttlCache[string, *info]
	timeout   time.Duration
	failedTTL time.Duration
}

func newNotices(efa *efaClient, ttl, timeout time.Duration) *notices {
	return &notices{efa: efa, cache: newTTLCache[string, *info](ttl),
		timeout: timeout, failedTTL: time.Minute}
}

// getMany returns the full notice for each id, nil if there is none.
func (n *notices) getMany(ctx context.Context, ids []string) map[string]*info {
	out := make(map[string]*info, len(ids))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, id := range ids {
		if in, ok := n.cache.lookup(id); ok {
			out[id] = in
			continue
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			in := n.fetch(ctx, id)
			mu.Lock()
			out[id] = in
			mu.Unlock()
		}(id)
	}
	wg.Wait()
	return out
}

func (n *notices) fetch(ctx context.Context, id string) *info {
	// a client that hangs up shouldn't cache a failure
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), n.timeout)
	defer cancel()
	var d addinfoResponse
	if err := n.efa.get(ctx, "XML_ADDINFO_REQUEST", url.Values{"filterInfoID": {id}}, &d); err != nil {
		// the departure monitor's copy is used meanwhile
		log.Printf("notice %s: %v", id, err)
		n.cache.put(id, nil, n.failedTTL)
		return nil
	}
	var found *info
	for i := range d.Infos.Current {
		if d.Infos.Current[i].ID == id {
			found = &d.Infos.Current[i]
		}
	}
	n.cache.put(id, found, 0)
	return found
}

// validityNow returns the validity period of in that includes now, with
// nil for an open end, and false if none does. A notice without periods
// is always valid.
func validityNow(in *info, now time.Time) (from, until *string, ok bool) {
	periods := in.Timestamps.Validity
	if len(periods) == 0 {
		return nil, nil, true
	}
	for _, p := range periods {
		var start, end time.Time
		var err error
		if p.From != "" {
			if start, err = time.Parse(time.RFC3339, p.From); err != nil {
				return nil, nil, true
			}
		}
		open := p.IsOpenEnd || p.To == ""
		if !open {
			if end, err = time.Parse(time.RFC3339, p.To); err != nil {
				return nil, nil, true
			}
		}
		if (p.From == "" || !now.Before(start)) && (open || !now.After(end)) {
			if p.From != "" {
				from = &p.From
			}
			if !open {
				until = &p.To
			}
			return from, until, true
		}
	}
	return nil, nil, false
}

// EFA's priorities as transport.rest's: bvgdisp shows the highest one of
// at least 100, so "low" and "veryLow" notices stay off the ticker.
var priorities = map[string]int{
	"veryLow": 25, "low": 50, "normal": 100, "high": 150, "veryHigh": 200,
}

// among notices of the same priority, bvgdisp shows the first one
var typeRank = map[string]int{"lineInfo": 0, "stopInfo": 1}

// noticeRef is a notice of the departures in a response: its first
// departure, and how many there are.
type noticeRef struct {
	info  info
	first int
	count int
}

type warningOut struct {
	ID         string  `json:"id"`
	Type       string  `json:"type,omitempty"`
	Summary    string  `json:"summary"`
	Text       string  `json:"text"`
	Priority   int     `json:"priority"`
	ValidFrom  *string `json:"validFrom"`
	ValidUntil *string `json:"validUntil"`
	Modified   string  `json:"modified,omitempty"`
}

// warnings returns the transport.rest warnings for refs: only the ones
// valid now, the most relevant first.
func (p *proxy) warnings(ctx context.Context, refs []*noticeRef, now time.Time) []warningOut {
	ids := make([]string, len(refs))
	for i, r := range refs {
		ids[i] = r.info.ID
	}
	full := p.notices.getMany(ctx, ids)
	type ranked struct {
		key [4]int
		w   warningOut
	}
	var out []ranked
	for _, r := range refs {
		in := full[r.info.ID]
		if in == nil {
			in = &r.info
		}
		from, until, ok := validityNow(in, now)
		if !ok {
			continue
		}
		links := in.InfoLinks
		if len(links) == 0 {
			links = r.info.InfoLinks
		}
		if len(links) == 0 {
			continue
		}
		summary, text := noticeText(links[0], p.cfg.maxText)
		if summary == "" && text == "" {
			continue
		}
		prio, ok := priorities[in.Priority]
		if !ok {
			prio = 100
		}
		rank, ok := typeRank[in.Type]
		if !ok {
			rank = 2
		}
		modified := in.Timestamps.LastModification
		if modified == "" {
			modified = in.Timestamps.Creation
		}
		out = append(out, ranked{[4]int{-prio, rank, -r.count, r.first}, warningOut{
			ID: r.info.ID, Type: in.Type, Summary: summary, Text: text,
			Priority: prio, ValidFrom: from, ValidUntil: until, Modified: modified,
		}})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].key, out[j].key
		for k := range a {
			if a[k] != b[k] {
				return a[k] < b[k]
			}
		}
		return false
	})
	ws := make([]warningOut, len(out))
	for i, r := range out {
		ws[i] = r.w
	}
	return ws
}

var (
	breakRe    = regexp.MustCompile(`(?i)<\s*(br|/p|/li|/div|/h\d|/tr)\b[^>]*>`)
	tagRe      = regexp.MustCompile(`<[^>]*>`)
	providerRe = regexp.MustCompile(`^\([^()]{1,12}\)$`) // a line like "(AVG)"
	ruleRe     = regexp.MustCompile(`^[-_=*~.\s]+$`)
	// characters that bvgdisp's font lacks: it leaves out a missing glyph
	fontReplacer = strings.NewReplacer(
		"„", "'", "“", "'", "”", "'", `"`, "'", "‚", "'", "‘", "'", "’", "'",
		"«", "'", "»", "'", "‹", "'", "›", "'", "•", "", "·", "", "▪", "",
		"—", "–", "−", "-", "…", "...", ";", ",", " ", " ", " ", " ",
		" ", " ", "​", "", "­", "",
	)
)

func clean(s string) string {
	return strings.Join(strings.Fields(fontReplacer.Replace(html.UnescapeString(s))), " ")
}

// plainLines returns the lines of an HTML notice as plain text.
func plainLines(s string) []string {
	s = tagRe.ReplaceAllString(breakRe.ReplaceAllString(s, "\n"), "")
	var lines []string
	for _, line := range strings.Split(fontReplacer.Replace(html.UnescapeString(s)), "\n") {
		line = strings.Join(strings.Fields(line), " ")
		if line != "" && !ruleRe.MatchString(line) {
			lines = append(lines, line)
		}
	}
	return lines
}

// shorten cuts s to at most n characters, at a word if it can.
func shorten(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	cut := n - 3
	for i := n - 3; i > n/2; i-- {
		if r[i] == ' ' {
			cut = i
			break
		}
	}
	return strings.TrimRight(string(r[:cut]), " ,.:-–(") + "..."
}

// noticeText returns the summary and the text of a notice for the ticker,
// which bvgdisp shows as "summary: text ***", with only the first line of
// text, so it's one line. maxText is for both together.
func noticeText(link infoLink, maxText int) (summary, text string) {
	for _, s := range []string{link.Subtitle, link.URLText, link.Title} {
		if summary = clean(s); summary != "" {
			break
		}
	}
	same := func(a, b string) bool {
		return strings.EqualFold(strings.ReplaceAll(a, "–", "-"), strings.ReplaceAll(b, "–", "-"))
	}
	// the text often repeats the summary, with or without its "Place: "
	short := summary
	if i := strings.Index(summary, ": "); i >= 0 {
		short = summary[i+2:]
	}
	body := link.HTMLText
	if body == "" {
		body = link.Content
	}
	var b strings.Builder
	for _, line := range plainLines(body) {
		if providerRe.MatchString(line) || same(line, summary) || same(line, short) {
			continue
		}
		if b.Len() > 0 {
			// <br> also breaks sentences: "(03:30 Uhr)<br>bis vsl. ..."
			last, _ := utf8.DecodeLastRuneInString(b.String())
			first, _ := utf8.DecodeRuneInString(line)
			if strings.ContainsRune(".:!?,(-–", last) || unicode.IsLower(first) || strings.ContainsRune(",)", first) {
				b.WriteByte(' ')
			} else {
				b.WriteString(". ")
			}
		}
		b.WriteString(line)
	}
	budget := max(maxText-utf8.RuneCountInString(summary)-2, 20)
	return summary, shorten(b.String(), budget)
}
