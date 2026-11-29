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

type noColors struct{}

func (noColors) get(string, string) *lineColor { return nil }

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

// gtfsColors has the line colors from the routes.txt of a GTFS feed. It
// checks for a new feed every interval, downloads it only if it changed,
// and keeps the colors in file, if that's set.
type gtfsColors struct {
	url       string
	file      string
	interval  time.Duration
	userAgent string
	client    *http.Client

	mu           sync.RWMutex
	byType       map[string]lineColor // "type|name"
	byName       map[string]lineColor // only names with one color
	lastModified string
}

func newGTFSColors(url, cacheDir string, interval time.Duration, userAgent string) *gtfsColors {
	c := &gtfsColors{url: url, interval: interval, userAgent: userAgent,
		client: &http.Client{Timeout: 10 * time.Minute}}
	if cacheDir != "" {
		c.file = filepath.Join(cacheDir, "colors.json")
		if err := c.load(); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("ignoring %s: %v", c.file, err)
		}
	}
	return c
}

func (c *gtfsColors) get(name, product string) *lineColor {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if col, ok := c.byType[gtfsProductType[product]+"|"+name]; ok {
		return &col
	}
	if col, ok := c.byName[name]; ok {
		return &col
	}
	return nil
}

func (c *gtfsColors) run() {
	for {
		if err := c.update(context.Background()); err != nil {
			log.Printf("GTFS update failed: %v", err)
		}
		time.Sleep(c.interval)
	}
}

type colorFile struct {
	LastModified string  `json:"lastModified"`
	Routes       []route `json:"routes"`
}

func (c *gtfsColors) load() error {
	b, err := os.ReadFile(c.file)
	if err != nil {
		return err
	}
	var f colorFile
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	c.set(f.Routes, f.LastModified)
	log.Printf("%d line colors from %s", len(f.Routes), c.file)
	return nil
}

func (c *gtfsColors) set(routes []route, lastModified string) {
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
	c.mu.Lock()
	c.byType, c.byName, c.lastModified = byType, byName, lastModified
	c.mu.Unlock()
}

func (c *gtfsColors) update(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", c.userAgent)
	c.mu.RLock()
	if c.lastModified != "" && len(c.byType) > 0 {
		req.Header.Set("If-Modified-Since", c.lastModified)
	}
	c.mu.RUnlock()
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		log.Printf("GTFS unchanged")
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", c.url, resp.Status)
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
	routes, err := readRoutes(tmp, size)
	if err != nil {
		return err
	}
	lastModified := resp.Header.Get("Last-Modified")
	c.set(routes, lastModified)
	log.Printf("%d line colors from %s", len(routes), c.url)
	if c.file != "" {
		if err := writeFileAtomic(c.file, colorFile{lastModified, routes}); err != nil {
			log.Printf("can't keep the line colors: %v", err)
		}
	}
	return nil
}

var hexColor = regexp.MustCompile(`^[0-9A-Fa-f]{6}$`)

// readRoutes returns the routes with a color from the routes.txt of a
// GTFS zip.
func readRoutes(r io.ReaderAt, size int64) ([]route, error) {
	z, err := zip.NewReader(r, size)
	if err != nil {
		return nil, err
	}
	for _, f := range z.File {
		if path.Base(f.Name) != "routes.txt" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		cr := csv.NewReader(rc)
		cr.FieldsPerRecord = -1
		cr.LazyQuotes = true
		header, err := cr.Read()
		if err != nil {
			return nil, err
		}
		col := map[string]int{}
		for i, h := range header {
			col[strings.TrimSpace(strings.TrimPrefix(h, "\uFEFF"))] = i
		}
		field := func(rec []string, name string) string {
			if i, ok := col[name]; ok && i < len(rec) {
				return strings.TrimSpace(rec[i])
			}
			return ""
		}
		var routes []route
		for {
			rec, err := cr.Read()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			name := strings.ReplaceAll(field(rec, "route_short_name"), " ", "")
			bg, fg := field(rec, "route_color"), field(rec, "route_text_color")
			if name == "" || !hexColor.MatchString(bg) {
				continue
			}
			if !hexColor.MatchString(fg) {
				fg = "FFFFFF"
			}
			routes = append(routes, route{gtfsType(field(rec, "route_type")), name,
				"#" + strings.ToLower(bg), "#" + strings.ToLower(fg)})
		}
		return routes, nil
	}
	return nil, errors.New("no routes.txt in the GTFS feed")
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
