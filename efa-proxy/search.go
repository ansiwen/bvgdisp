package main

import (
	"sort"
	"strings"
	"unicode"
)

// station is a station of a GTFS feed, for the stop search. Weight is its
// number of stops (platforms): bigger stations rank first.
type station struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Weight int    `json:"weight,omitempty"`
}

// stationIndex searches stations by the start of the words of their names,
// as the web UI's search box needs it: "Markt" finds Marktplatz, "Schlossp"
// Durlach Schlossplatz. Case, umlauts and ß don't matter.
type stationIndex struct {
	stations []indexedStation
	byID     map[string]int // index in stations
}

type indexedStation struct {
	station
	words []string
}

// nameAliases are the words a name word also stands for: KVV's names
// shorten Karlsruhe to "KA", eg. "KA Marktplatz (Pyramide U)", and have
// both "Hbf" and "Hauptbahnhof".
var nameAliases = map[string][]string{
	"ka":           {"karlsruhe"},
	"hbf":          {"hauptbahnhof"},
	"hauptbahnhof": {"hbf"},
}

// fold makes the spellings of a word the same: "Mühlburg", "Muehlburg" and
// "Muhlburg" are all "muhlburg", "Schloß" and "Schloss" "schloss".
var fold = strings.NewReplacer(
	"ä", "a", "ö", "o", "ü", "u", "ß", "ss", "ae", "a", "oe", "o", "ue", "u",
	"é", "e", "è", "e", "ê", "e", "ë", "e", "à", "a", "â", "a", "ç", "c",
	"î", "i", "ï", "i", "ô", "o", "û", "u",
)

// words returns the folded words of s.
func words(s string) []string {
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		out = append(out, fold.Replace(w))
	}
	return out
}

func newStationIndex(stations []station) *stationIndex {
	idx := &stationIndex{
		stations: make([]indexedStation, 0, len(stations)),
		byID:     make(map[string]int, len(stations)),
	}
	for _, s := range stations {
		if _, dup := idx.byID[s.ID]; !dup {
			idx.byID[s.ID] = len(idx.stations)
		}
		ws := words(s.Name)
		for _, w := range ws {
			ws = append(ws, nameAliases[w]...)
		}
		idx.stations = append(idx.stations, indexedStation{s, ws})
	}
	return idx
}

// search returns the n best stations for query. Each word of the query has
// to be the start of a word of the name, or, from 3 letters on, part of
// one: "platz" finds Marktplatz too, but after the stations whose words
// start with it.
func (idx *stationIndex) search(query string, n int) []stopOut {
	qs := words(query)
	if len(qs) == 0 {
		return []stopOut{}
	}
	type hit struct {
		s     *indexedStation
		score int
	}
	var hits []hit
	for i := range idx.stations {
		s := &idx.stations[i]
		score := 0
		for _, q := range qs {
			best := 0
			for _, w := range s.words {
				if strings.HasPrefix(w, q) {
					best = 2
					break
				}
				if len(q) >= 3 && strings.Contains(w, q) {
					best = 1
				}
			}
			if best == 0 {
				score = 0
				break
			}
			score += best
		}
		if score > 0 {
			hits = append(hits, hit{s, score})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if a.score != b.score {
			return a.score > b.score
		}
		if a.s.Weight != b.s.Weight {
			return a.s.Weight > b.s.Weight
		}
		if len(a.s.Name) != len(b.s.Name) {
			return len(a.s.Name) < len(b.s.Name)
		}
		return a.s.Name < b.s.Name
	})
	out := []stopOut{}
	for _, h := range hits {
		if len(out) == n {
			break
		}
		out = append(out, stopOut{"stop", h.s.ID, h.s.Name})
	}
	return out
}

// stop returns the station with the ID id.
func (idx *stationIndex) stop(id string) (stopOut, bool) {
	i, ok := idx.byID[id]
	if !ok {
		return stopOut{}, false
	}
	return stopOut{"stop", idx.stations[i].ID, idx.stations[i].Name}, true
}
