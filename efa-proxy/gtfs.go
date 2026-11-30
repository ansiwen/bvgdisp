package main

import (
	"archive/zip"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type lineColor struct {
	FG string `json:"fg"`
	BG string `json:"bg"`
}

type colorSource interface {
	get(name, product string) *lineColor
}

// stopSource searches stations by name, and finds one by its ID.
type stopSource interface {
	search(query string, n int) []stopOut
	stop(id string) (stopOut, bool)
}

type noGTFS struct{}

func (noGTFS) get(string, string) *lineColor { return nil }

func (noGTFS) search(string, int) []stopOut { return []stopOut{} }

func (noGTFS) stop(string) (stopOut, bool) { return stopOut{}, false }

// gtfsProductType is the GTFS route_type of a product, to tell apart lines
// of the same name, eg. KVV's tram E and S-Bahn E.
var gtfsProductType = map[string]string{
	"tram": "0", "subway": "1", "suburban": "2", "regional": "2",
	"express": "2", "bus": "3", "ferry": "4",
}

// gtfsType returns a GTFS route_type, also an extended one, as a basic one.
func gtfsType(routeType string) string {
	t, err := strconv.Atoi(strings.TrimSpace(routeType))
	if err != nil || t < 100 {
		return strings.TrimSpace(routeType)
	}
	if b, ok := map[int]string{1: "2", 2: "2", 3: "2", 4: "1", 7: "3", 8: "3",
		9: "0", 10: "4", 12: "4"}[t/100]; ok {
		return b
	}
	return strconv.Itoa(t)
}

type route struct {
	Type string `json:"type"`
	Name string `json:"name"`
	BG   string `json:"bg"`
	FG   string `json:"fg"`
}

// gtfsFeed has the line colors (routes.txt) and the stations (stops.txt)
// of a GTFS feed. It checks for a new feed every interval, downloads it
// only if it changed, and keeps what it uses in file, if that's set.
type gtfsFeed struct {
	url       string
	file      string
	interval  time.Duration
	userAgent string
	client    *http.Client

	mu           sync.RWMutex
	byType       map[string]lineColor // "type|name"
	byName       map[string]lineColor // only names with one color
	stations     *stationIndex
	lastModified string
}

func newGTFSFeed(url, cacheDir string, interval time.Duration, userAgent string) *gtfsFeed {
	g := &gtfsFeed{url: url, interval: interval, userAgent: userAgent,
		client: &http.Client{Timeout: 10 * time.Minute}}
	if cacheDir != "" {
		// not colors.json, as up to 2026-11: that has no stations, and
		// would make the feed "not modified"
		g.file = filepath.Join(cacheDir, "gtfs.json")
		if err := g.load(); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("ignoring %s: %v", g.file, err)
		}
	}
	return g
}

func (g *gtfsFeed) get(name, product string) *lineColor {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if col, ok := g.byType[gtfsProductType[product]+"|"+name]; ok {
		return &col
	}
	if col, ok := g.byName[name]; ok {
		return &col
	}
	return nil
}

func (g *gtfsFeed) search(query string, n int) []stopOut {
	g.mu.RLock()
	idx := g.stations
	g.mu.RUnlock()
	if idx == nil {
		return []stopOut{}
	}
	return idx.search(query, n)
}

func (g *gtfsFeed) stop(id string) (stopOut, bool) {
	g.mu.RLock()
	idx := g.stations
	g.mu.RUnlock()
	if idx == nil {
		return stopOut{}, false
	}
	return idx.stop(id)
}

func (g *gtfsFeed) run() {
	for {
		err := g.update(context.Background())
		if err != nil {
			log.Printf("GTFS update failed: %v", err)
		}
		time.Sleep(g.nextUpdate(err))
	}
}

// retryInterval is how long to wait after a failed update: without it, a
// start without a network yet would leave out the colors and the stop
// search for a whole interval.
const retryInterval = 10 * time.Minute

func (g *gtfsFeed) nextUpdate(err error) time.Duration {
	if err != nil {
		return min(g.interval, retryInterval)
	}
	return g.interval
}

type feedFile struct {
	LastModified string    `json:"lastModified"`
	Routes       []route   `json:"routes"`
	Stations     []station `json:"stations"`
}

func (g *gtfsFeed) load() error {
	b, err := os.ReadFile(g.file)
	if err != nil {
		return err
	}
	var f feedFile
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	g.set(f.Routes, f.Stations, f.LastModified)
	log.Printf("%d line colors and %d stations from %s", len(f.Routes), len(f.Stations), g.file)
	return nil
}

func (g *gtfsFeed) set(routes []route, stations []station, lastModified string) {
	byType := map[string]lineColor{}
	colors := map[string]map[lineColor]bool{}
	for _, r := range routes {
		col := lineColor{FG: r.FG, BG: r.BG}
		byType[r.Type+"|"+r.Name] = col
		if colors[r.Name] == nil {
			colors[r.Name] = map[lineColor]bool{}
		}
		colors[r.Name][col] = true
	}
	byName := map[string]lineColor{}
	for name, cols := range colors {
		if len(cols) == 1 {
			for col := range cols {
				byName[name] = col
			}
		}
	}
	idx := newStationIndex(stations)
	g.mu.Lock()
	g.byType, g.byName, g.stations, g.lastModified = byType, byName, idx, lastModified
	g.mu.Unlock()
}

func (g *gtfsFeed) update(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", g.userAgent)
	g.mu.RLock()
	if g.lastModified != "" && len(g.byType) > 0 && g.stations != nil && len(g.stations.stations) > 0 {
		req.Header.Set("If-Modified-Since", g.lastModified)
	}
	g.mu.RUnlock()
	resp, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		log.Printf("GTFS unchanged")
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", g.url, resp.Status)
	}
	// the zip can be large, and zip needs to seek
	tmp, err := os.CreateTemp("", "efa-proxy-gtfs-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	size, err := io.Copy(tmp, resp.Body)
	if err != nil {
		return err
	}
	z, err := zip.NewReader(tmp, size)
	if err != nil {
		return err
	}
	routes, err := readRoutes(z)
	if err != nil {
		return err
	}
	stations, err := readStations(z)
	if err != nil {
		// the colors still work
		log.Printf("no stations from the GTFS feed: %v", err)
	}
	lastModified := resp.Header.Get("Last-Modified")
	g.set(routes, stations, lastModified)
	log.Printf("%d line colors and %d stations from %s", len(routes), len(stations), g.url)
	if g.file != "" {
		if err := writeFileAtomic(g.file, feedFile{lastModified, routes, stations}); err != nil {
			log.Printf("can't keep the GTFS data: %v", err)
		}
	}
	return nil
}

var hexColor = regexp.MustCompile(`^[0-9A-Fa-f]{6}$`)

// csvFile reads a file of a GTFS zip, calling row with a function that
// returns a column of the current row by name.
func csvFile(z *zip.Reader, name string, row func(field func(string) string)) error {
	for _, f := range z.File {
		if path.Base(f.Name) != name {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		defer rc.Close()
		cr := csv.NewReader(rc)
		cr.FieldsPerRecord = -1
		cr.LazyQuotes = true
		cr.ReuseRecord = true
		header, err := cr.Read()
		if err != nil {
			return err
		}
		col := map[string]int{}
		for i, h := range header {
			col[strings.TrimSpace(strings.TrimPrefix(h, "\uFEFF"))] = i
		}
		for {
			rec, err := cr.Read()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			row(func(name string) string {
				if i, ok := col[name]; ok && i < len(rec) {
					return strings.TrimSpace(rec[i])
				}
				return ""
			})
		}
	}
	return fmt.Errorf("no %s in the GTFS feed", name)
}

// readRoutes returns the routes with a color.
func readRoutes(z *zip.Reader) ([]route, error) {
	var routes []route
	err := csvFile(z, "routes.txt", func(field func(string) string) {
		name := strings.ReplaceAll(field("route_short_name"), " ", "")
		bg, fg := field("route_color"), field("route_text_color")
		if name == "" || !hexColor.MatchString(bg) {
			return
		}
		if !hexColor.MatchString(fg) {
			fg = "FFFFFF"
		}
		routes = append(routes, route{gtfsType(field("route_type")), name,
			"#" + strings.ToLower(bg), "#" + strings.ToLower(fg)})
	})
	return routes, err
}

// KVV's stations are "P" + their DHID, eg. Pde:08212:1011, and EFA takes
// the DHID as a stop ID
var prefixedDHID = regexp.MustCompile(`^P([a-z]{2}:\d+:\d+)$`)

// readStations returns the stations (location_type 1) of stops.txt, with
// their number of stops (platforms) as weight. A feed without stations
// has its stops without a parent instead.
func readStations(z *zip.Reader) ([]station, error) {
	type row struct{ id, name, typ, parent string }
	var rows []row
	err := csvFile(z, "stops.txt", func(field func(string) string) {
		rows = append(rows, row{field("stop_id"), field("stop_name"),
			field("location_type"), field("parent_station")})
	})
	if err != nil {
		return nil, err
	}
	children := map[string]int{}
	hasStations := false
	for _, r := range rows {
		if r.parent != "" {
			children[r.parent]++
		}
		hasStations = hasStations || r.typ == "1"
	}
	var stations []station
	for _, r := range rows {
		if r.id == "" || r.name == "" {
			continue
		}
		if hasStations && r.typ != "1" || !hasStations && (r.parent != "" || r.typ != "" && r.typ != "0") {
			continue
		}
		id := r.id
		if m := prefixedDHID.FindStringSubmatch(id); m != nil {
			id = m[1]
		}
		stations = append(stations, station{ID: id, Name: r.name, Weight: children[r.id]})
	}
	return stations, nil
}

func writeFileAtomic(name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	tmp := name + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, name)
}
