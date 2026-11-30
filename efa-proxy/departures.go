package main

import (
	"context"
	"encoding/json"
	"log"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// products are the ones bvgdisp can filter, as query parameters like
// bus=false
var products = []string{"bus", "tram", "subway", "regional", "suburban", "ferry", "express"}

// EFA's product classes (MOT types). 0 is any train, from regional to ICE.
var classProduct = map[int]string{
	1: "suburban", 2: "subway", 3: "tram", 4: "tram", 5: "bus", 6: "bus",
	7: "bus", 8: "tram", 9: "ferry", 10: "bus", 11: "bus", 13: "regional",
	14: "express", 15: "express", 16: "express", 17: "bus", 18: "regional",
	19: "bus",
}

var expressRe = regexp.MustCompile(`^(ICE|ICD|IC|EC|ECE|EN|NJ|TGV|RJX?|FLX|EST|THA|D)$`)

func isLongDistance(class int) bool {
	return class == 0 || class == 14 || class == 15 || class == 16
}

func productOf(t *transportation) string {
	if t.Product.Class == nil {
		return "regional"
	}
	class := *t.Product.Class
	if class == 0 {
		first, _, _ := strings.Cut(t.Name, " ")
		if expressRe.MatchString(first) {
			return "express"
		}
		return "regional"
	}
	if p, ok := classProduct[class]; ok {
		return p
	}
	return "regional"
}

func lineName(t *transportation) string {
	if t.Product.Class != nil && isLongDistance(*t.Product.Class) {
		// eg. "ICE 266 Baden-Kurier", whose number is only "266"
		words := strings.Fields(t.Name)
		if len(words) >= 2 && words[1][0] >= '0' && words[1][0] <= '9' {
			return words[0] + " " + words[1]
		}
	}
	for _, s := range []string{t.DisassembledName, t.Number, t.Name} {
		if s != "" {
			return strings.ReplaceAll(s, " ", "") // "RE 1" as "RE1"
		}
	}
	return ""
}

type departureOut struct {
	When        *string `json:"when"` // null when cancelled
	PlannedWhen string  `json:"plannedWhen"`
	Delay       *int    `json:"delay"`
	Direction   string  `json:"direction"`
	Line        lineOut `json:"line"`
	Cancelled   bool    `json:"cancelled,omitempty"`
}

type lineOut struct {
	Name    string     `json:"name"`
	Product string     `json:"product"`
	Color   *lineColor `json:"color,omitempty"`
}

type departuresOut struct {
	Departures []departureOut `json:"departures"`
	Warnings   []warningOut   `json:"warnings"`
}

type depQuery struct {
	stop     string
	when     *time.Time // nil: now
	results  int
	duration time.Duration
	products map[string]bool // false: leave out
	single   bool            // without the assigned stops
}

type dmKey struct {
	stop   string
	minute int64 // of when, -1 for now
	single bool
}

// departureMonitor returns EFA's departures at q.stop from q.when on, and
// false if there is no such stop. Like KVV's own departure monitor, EFA
// adds the departures of its assigned stops, eg. the trams in front of a
// station, unless q.single.
func (p *proxy) departureMonitor(ctx context.Context, q depQuery) ([]json.RawMessage, bool, error) {
	key := dmKey{q.stop, -1, q.single}
	params := url.Values{
		"type_dm": {"stop"}, "name_dm": {q.stop}, "mode": {"direct"},
		"useRealtime": {"1"}, "depType": {"stopEvents"}, "useAllStops": {"0"},
		"includeCompleteStopSeq": {"0"}, "limit": {strconv.Itoa(p.cfg.limit)},
	}
	if q.single {
		params.Set("deleteAssignedStops_dm", "1")
	}
	if q.when != nil {
		lt := q.when.In(efaZone) // itdDate and itdTime are local time
		params.Set("itdDate", lt.Format("20060102"))
		params.Set("itdTime", lt.Format("1504"))
		params.Set("itdDateTimeDepArr", "dep")
		key.minute = q.when.Unix() / 60
	}
	if d, ok := p.dm.lookup(key); ok {
		return d.StopEvents, len(d.Locations) > 0, nil
	}
	var d dmResponse
	if err := p.efa.get(ctx, "XML_DM_REQUEST", params, &d); err != nil {
		return nil, false, err
	}
	p.dm.put(key, &d, 0)
	return d.StopEvents, len(d.Locations) > 0, nil
}

type departure struct {
	at    time.Time
	out   departureOut
	infos []info
}

// translate returns e as a transport.rest departure, or false if it's
// left out.
func (p *proxy) translate(e *stopEvent, start time.Time, q depQuery) (departure, bool) {
	t := e.Transportation
	if t == nil {
		return departure{}, false
	}
	product := productOf(t)
	if !q.products[product] {
		return departure{}, false
	}
	planned, err := time.Parse(time.RFC3339, e.DepartureTimePlanned)
	if err != nil {
		return departure{}, false
	}
	at := planned
	var delay *int
	if e.DepartureTimeEstimated != "" {
		if est, err := time.Parse(time.RFC3339, e.DepartureTimeEstimated); err == nil {
			at = est
			d := int(est.Sub(planned).Seconds())
			delay = &d
		}
	}
	// more than a minute gone, or later than duration
	if at.Before(start.Add(-time.Minute)) || planned.After(start.Add(q.duration)) {
		return departure{}, false
	}
	name := lineName(t)
	direction := p.shortName(strings.Join(strings.Fields(t.Destination.Name), " "))
	if name == "" || direction == "" {
		return departure{}, false
	}
	cancelled := e.IsCancelled
	for _, s := range e.RealtimeStatus {
		cancelled = cancelled || s == "TRIP_CANCELLED"
	}
	var when *string
	if !cancelled {
		w := e.DepartureTimePlanned
		if delay != nil {
			w = e.DepartureTimeEstimated
		}
		when = &w
	}
	return departure{at, departureOut{
		When: when, PlannedWhen: e.DepartureTimePlanned, Delay: delay,
		Direction: direction, Cancelled: cancelled,
		Line: lineOut{Name: name, Product: product, Color: p.colors.get(name, product)},
	}, e.Infos}, true
}

func (p *proxy) departures(ctx context.Context, q depQuery) (*departuresOut, error) {
	now := p.now()
	start := now
	if q.when != nil {
		start = *q.when
	}
	events, found, err := p.departureMonitor(ctx, q)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, httpError{404, "unknown stop " + q.stop}
	}
	var deps []departure
	for _, raw := range events {
		var e stopEvent
		if err := json.Unmarshal(raw, &e); err != nil {
			log.Printf("skipping a departure at %s: %v", q.stop, err)
			continue
		}
		if d, ok := p.translate(&e, start, q); ok {
			deps = append(deps, d)
		}
	}
	// bvgdisp shows them in this order
	sort.SliceStable(deps, func(i, j int) bool { return deps[i].at.Before(deps[j].at) })
	if len(deps) > q.results {
		deps = deps[:q.results]
	}
	out := &departuresOut{Departures: make([]departureOut, len(deps))}
	var refs []*noticeRef
	byID := map[string]*noticeRef{}
	for i, d := range deps {
		out.Departures[i] = d.out
		for _, in := range d.infos {
			if in.ID == "" {
				continue
			}
			if r := byID[in.ID]; r != nil {
				r.count++
			} else {
				r = &noticeRef{info: in, first: i, count: 1}
				byID[in.ID] = r
				refs = append(refs, r)
			}
		}
	}
	out.Warnings = p.warnings(ctx, refs, now)
	if out.Warnings == nil {
		out.Warnings = []warningOut{}
	}
	return out, nil
}

// stopOut is a stop as hafas-rest-api's /locations has it, with only the
// fields that bvgdisp's web UI reads.
type stopOut struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

// locations searches stations by name, for the web UI of bvgdisp, in the
// stations of the GTFS feed. Before its first download, eg. in the seconds
// after the first start, or without -gtfs-url, it finds nothing.
func (p *proxy) locations(query string, results int) []stopOut {
	stops := p.stops.search(query, results)
	for i := range stops {
		stops[i].Name = p.shortName(stops[i].Name)
	}
	return stops
}

// stop returns the station with the ID id, as hafas-rest-api's /stops/<id>
// has it, for the web UI of bvgdisp to show the configured station's name.
// It knows the stations of the GTFS feed, by their DHIDs, which /locations
// gives, but not EFA's numeric IDs.
func (p *proxy) stop(id string) (stopOut, error) {
	s, ok := p.stops.stop(id)
	if !ok {
		return stopOut{}, httpError{404, "stop not found"}
	}
	s.Name = p.shortName(s.Name)
	return s, nil
}

// shortName returns name without the first of -name-prefixes it starts
// with, eg. "KA Marktplatz (Pyramide U)" as "Marktplatz (Pyramide U)": in a
// Karlsruhe service, Karlsruhe goes without saying. A name that would be
// empty, eg. "Karlsruhe", stays.
func (p *proxy) shortName(name string) string {
	for _, prefix := range p.cfg.namePrefixes {
		if rest, ok := strings.CutPrefix(name, prefix); ok && strings.TrimSpace(rest) != "" {
			return strings.TrimSpace(rest)
		}
	}
	return name
}
