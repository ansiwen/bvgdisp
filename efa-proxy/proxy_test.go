package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// the time of the fixtures in testdata
var fixtureNow = time.Date(2026, 11, 29, 15, 55, 0, 0, time.UTC)

// fakeEFA serves the fixtures like an EFA server, and records the requests.
type fakeEFA struct {
	*httptest.Server
	mu       sync.Mutex
	requests []*url.URL
	fail     map[string]bool // request names that answer 500
}

func newFakeEFA(t *testing.T) *fakeEFA {
	f := &fakeEFA{fail: map[string]bool{}}
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	dm, addinfo := read("dm.json"), read("addinfo.json")
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.URL)
		fail := f.fail[strings.TrimPrefix(r.URL.Path, "/efa/")]
		f.mu.Unlock()
		if r.URL.Query().Get("outputFormat") != "rapidJSON" {
			http.Error(w, "no rapidJSON", 400)
			return
		}
		if fail {
			http.Error(w, "down", 500)
			return
		}
		switch r.URL.Path {
		case "/efa/XML_DM_REQUEST":
			if r.URL.Query().Get("name_dm") == "7999999" {
				w.Write([]byte(`{"version":"11","systemMessages":[],"locations":[]}`))
				return
			}
			w.Write(dm)
		case "/efa/XML_ADDINFO_REQUEST":
			// like the real one: only the asked for notice, or {}
			var d struct {
				Infos struct {
					Current []json.RawMessage `json:"current"`
				} `json:"infos"`
			}
			json.Unmarshal(addinfo, &d)
			id := r.URL.Query().Get("filterInfoID")
			for _, raw := range d.Infos.Current {
				var in struct{ ID string }
				json.Unmarshal(raw, &in)
				if in.ID == id {
					w.Write([]byte(`{"infos":{"current":[` + string(raw) + `]}}`))
					return
				}
			}
			w.Write([]byte(`{"infos":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeEFA) count(request string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, u := range f.requests {
		if strings.HasSuffix(u.Path, "/"+request) {
			n++
		}
	}
	return n
}

func (f *fakeEFA) last(request string) url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.requests) - 1; i >= 0; i-- {
		if strings.HasSuffix(f.requests[i].Path, "/"+request) {
			return f.requests[i].Query()
		}
	}
	return nil
}

type fakeColors map[string]lineColor

func (c fakeColors) get(name, product string) *lineColor {
	if col, ok := c[name]; ok {
		return &col
	}
	return nil
}

func newTestProxy(t *testing.T) (*proxy, *fakeEFA) {
	efa := newFakeEFA(t)
	p := newProxy(config{
		efaURL: efa.URL + "/efa/", timeout: 5 * time.Second, cacheTTL: time.Minute,
		infoTTL: time.Minute, limit: 40, maxText: 300, userAgent: "test",
		namePrefixes: []string{"Karlsruhe, ", "Karlsruhe ", "KA "},
	}, fakeColors{
		"2":  {FG: "#ffffff", BG: "#0069b9"},
		"S5": {FG: "#000000", BG: "#f39b9a"},
	}, noGTFS{})
	p.now = func() time.Time { return fixtureNow }
	return p, efa
}

func get(t *testing.T, p *proxy, target string) (int, []byte) {
	t.Helper()
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest("GET", target, nil))
	return w.Code, w.Body.Bytes()
}

func str(s string) *string { return &s }
func num(n int) *int       { return &n }

func TestDepartures(t *testing.T) {
	p, efa := newTestProxy(t)
	code, body := get(t, p, "/stops/7000090/departures?results=14&duration=60&pretty=false&sparse=true&language=de")
	if code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	if bytes.ContainsAny(body, "\n\t") || bytes.Contains(body, []byte(`\u00`)) {
		t.Errorf("want compact UTF-8 JSON, got %s", body)
	}
	var got departuresOut
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	want := []departureOut{
		// sorted by the estimated time
		{When: str("2026-11-29T15:59:12Z"), PlannedWhen: "2026-11-29T15:58:00Z", Delay: num(72),
			Direction: "Pforzheim Hbf", Line: lineOut{"S5", "suburban", &lineColor{"#000000", "#f39b9a"}}},
		{When: str("2026-11-29T16:00:00Z"), PlannedWhen: "2026-11-29T16:00:00Z", Delay: num(0),
			Direction: "Basel Bad Bf", Line: lineOut{"ICE 266", "express", nil}},
		{When: str("2026-11-29T16:01:30Z"), PlannedWhen: "2026-11-29T15:57:00Z", Delay: num(270),
			Direction: "Knielingen Nord über Hbf (Umleitung)", Line: lineOut{"2", "tram", &lineColor{"#ffffff", "#0069b9"}}},
		{When: nil, PlannedWhen: "2026-11-29T16:02:00Z", Direction: "Mannheim Hbf",
			Line: lineOut{"RE1", "regional", nil}, Cancelled: true},
		{When: str("2026-11-29T16:05:00Z"), PlannedWhen: "2026-11-29T16:05:00Z",
			Direction: "Rastatt", Line: lineOut{"SEV", "bus", nil}},
		{When: str("2026-11-29T16:06:00Z"), PlannedWhen: "2026-11-29T16:06:00Z",
			Direction: "Eugen-Geck-Straße", Line: lineOut{"50", "bus", nil}}, // "KA Eugen-Geck-Straße"
	}
	// left out: the tram 3 left 2 minutes ago, the S4 is after duration,
	// two departures are broken
	if !reflect.DeepEqual(got.Departures, want) {
		g, _ := json.MarshalIndent(got.Departures, "", " ")
		t.Errorf("departures:\n%s", g)
	}

	wantWarnings := []warningOut{
		// on two departures
		{ID: "100004568_KVV_ICSKVV", Type: "lineInfo",
			Summary:  "Rastatt - Achern: S7/S71 entfallen zwei Wochen lang",
			Text:     "Linie(n): S7, S71. Ersatzverkehr: Ersatzbusse Rastatt <-> Baden-Baden",
			Priority: 100, ValidFrom: str("2026-11-23T04:00:00Z"), Modified: "2026-11-20T09:00:00Z"},
		{ID: "100004572_KVV_ICSKVV", Type: "lineInfo",
			Summary: "Karlsruhe: Bauarbeiten zwischen Weinbrennerplatz und Mathystraße",
			Text: "Von Montag, 23. November 2026 (03:30 Uhr) bis vsl. Montag, 8. März 2027 (03:30 Uhr) " +
				"ist der Streckenabschnitt zwischen Weinbrennerplatz und Mathystraße aufgrund von Bauarbeiten gesperrt. " +
				"Die Linien 2, 5 und 17 werden umgeleitet.",
			Priority: 100, ValidFrom: str("2026-11-23T02:07:00Z"), ValidUntil: str("2027-03-08T02:00:59Z"),
			Modified: "2026-11-16T07:18:00Z"},
		// after the line notices
		{ID: "100003670_KVV_ICSKVV", Type: "stopInfo", Summary: "Separates Ticket notwendig!",
			Text: "Tickets gelten nicht.", Priority: 100, Modified: "2026-01-20T13:40:00Z"},
		// bvgdisp doesn't show it: below 100
		{ID: "100000001_KVV_ICSKVV", Type: "lineInfo", Summary: "S5: Neue Fahrzeuge",
			Text: "'Mehr Platz' ab sofort", Priority: 50, ValidFrom: str("2026-11-01T10:00:00Z"),
			Modified: "2026-11-01T10:00:00Z"},
		// left out: 100004599 is only valid in December
	}
	if !reflect.DeepEqual(got.Warnings, wantWarnings) {
		g, _ := json.MarshalIndent(got.Warnings, "", " ")
		t.Errorf("warnings:\n%s", g)
	}

	q := efa.last("XML_DM_REQUEST")
	for k, v := range map[string]string{"name_dm": "7000090", "type_dm": "stop", "useRealtime": "1",
		"depType": "stopEvents", "limit": "40", "outputFormat": "rapidJSON"} {
		if q.Get(k) != v {
			t.Errorf("DM request %s=%q, want %q", k, q.Get(k), v)
		}
	}
	for _, k := range []string{"deleteAssignedStops_dm", "itdDate", "itdTime"} {
		if q.Has(k) {
			t.Errorf("DM request has %s", k)
		}
	}

	// all from the caches now
	dm, addinfo := efa.count("XML_DM_REQUEST"), efa.count("XML_ADDINFO_REQUEST")
	if addinfo != 5 {
		t.Errorf("%d ADDINFO requests, want one per notice", addinfo)
	}
	get(t, p, "/stops/7000090/departures?results=14&duration=60")
	if efa.count("XML_DM_REQUEST") != dm || efa.count("XML_ADDINFO_REQUEST") != addinfo {
		t.Errorf("the second request wasn't cached")
	}
}

func TestDeparturesFilters(t *testing.T) {
	p, _ := newTestProxy(t)
	_, body := get(t, p, "/stops/7000090/departures?results=2&duration=60&bus=false&express=false&tram=0")
	var got departuresOut
	json.Unmarshal(body, &got)
	var names []string
	for _, d := range got.Departures {
		names = append(names, d.Line.Name)
	}
	if !reflect.DeepEqual(names, []string{"S5", "RE1"}) {
		t.Errorf("departures %v, want [S5 RE1]", names)
	}
	// only the notices of these departures
	var ids []string
	for _, w := range got.Warnings {
		ids = append(ids, w.ID)
	}
	if !reflect.DeepEqual(ids, []string{"100000001_KVV_ICSKVV"}) {
		t.Errorf("warnings %v", ids)
	}
}

func TestDeparturesWhenAndSingle(t *testing.T) {
	p, efa := newTestProxy(t)
	when := time.Date(2026, 11, 29, 16, 30, 0, 0, time.UTC).Unix()
	target := "/single/stops/de:08212:90/departures?duration=120&when=" + itoa(when)
	code, body := get(t, p, target)
	if code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	q := efa.last("XML_DM_REQUEST")
	// local time, CET in November
	for k, v := range map[string]string{"name_dm": "de:08212:90", "itdDate": "20261129",
		"itdTime": "1730", "itdDateTimeDepArr": "dep", "deleteAssignedStops_dm": "1"} {
		if q.Get(k) != v {
			t.Errorf("DM request %s=%q, want %q", k, q.Get(k), v)
		}
	}
	var got departuresOut
	json.Unmarshal(body, &got)
	// the fixture's departures are before when, except the S4
	if len(got.Departures) != 1 || got.Departures[0].Line.Name != "S4" {
		t.Errorf("departures %+v", got.Departures)
	}
	if got.Warnings == nil || len(got.Warnings) != 0 {
		t.Errorf("want warnings [], got %v", got.Warnings)
	}
	n := efa.count("XML_DM_REQUEST")
	get(t, p, target) // the same minute: cached
	get(t, p, "/single/stops/de:08212:90/departures?when="+itoa(when+59))
	if efa.count("XML_DM_REQUEST") != n {
		t.Errorf("same minute not cached")
	}
	get(t, p, "/single/stops/de:08212:90/departures?when="+itoa(when+60))
	get(t, p, "/stops/de:08212:90/departures?when="+itoa(when))
	if efa.count("XML_DM_REQUEST") != n+2 {
		t.Errorf("another minute or without /single should ask EFA again")
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestNoticeLookupFails(t *testing.T) {
	p, efa := newTestProxy(t)
	efa.fail["XML_ADDINFO_REQUEST"] = true
	_, body := get(t, p, "/stops/7000090/departures?duration=60")
	var got departuresOut
	json.Unmarshal(body, &got)
	// without the validity, all of them, open ended
	if len(got.Warnings) != 5 {
		t.Fatalf("%d warnings, want 5", len(got.Warnings))
	}
	for _, w := range got.Warnings {
		if w.ValidFrom != nil || w.ValidUntil != nil {
			t.Errorf("%s has a validity", w.ID)
		}
	}
	// the failures are cached for a while
	n := efa.count("XML_ADDINFO_REQUEST")
	get(t, p, "/stops/7000090/departures?duration=60&results=11")
	if efa.count("XML_ADDINFO_REQUEST") != n {
		t.Errorf("failed lookups weren't cached")
	}
}

func TestErrors(t *testing.T) {
	p, efa := newTestProxy(t)
	for target, code := range map[string]int{
		"/stops/7999999/departures":           404,
		"/stops/bad%20id/departures":          400,
		"/stops/7000090/departures?when=x":    400,
		"/stops/7000090/departures?results=":  200,
		"/stops/7000090/departures?results=x": 400,
		"/stops/7000090/arrivals":             404,
		"/locations":                          400,
		"/stops?query=x":                      404,
		"/nope":                               404,
		"/":                                   200,
		"/single/":                            200,
	} {
		if got, body := get(t, p, target); got != code {
			t.Errorf("%s: status %d, want %d: %s", target, got, code, body)
		}
	}
	efa.fail["XML_DM_REQUEST"] = true
	if code, _ := get(t, p, "/stops/7000091/departures"); code != 502 {
		t.Errorf("EFA down: status %d, want 502", code)
	}
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest("POST", "/locations", nil))
	if w.Code != 405 {
		t.Errorf("POST: status %d", w.Code)
	}
}

// TestHTTP10 sends the request as bvgdisp does, and checks what bvgdisp
// relies on: an HTTP/1.0 answer without chunks, a Date header, the CORS
// header for its web UI.
func TestHTTP10(t *testing.T) {
	p, _ := newTestProxy(t)
	srv := httptest.NewServer(p)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	conn, err := net.Dial("tcp", host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	io.WriteString(conn, "GET /stops/7000090/departures?results=14&duration=600&pretty=false&sparse=true&language=de&when=1795967700"+
		" HTTP/1.0\r\nHost: "+host+"\r\nConnection: close\r\nUser-Agent: compat\r\n\r\n")
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	raw, err := io.ReadAll(conn) // the server closes the connection
	if err != nil {
		t.Fatal(err)
	}
	head, body, _ := bytes.Cut(raw, []byte("\r\n\r\n"))
	if !bytes.HasPrefix(head, []byte("HTTP/1.0 200 OK\r\n")) {
		t.Errorf("status line: %q", head)
	}
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(raw)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := http.ParseTime(resp.Header.Get("Date")); err != nil {
		t.Errorf("Date header: %v", err)
	}
	if len(resp.TransferEncoding) != 0 || resp.Header.Get("Content-Length") != itoa(int64(len(body))) {
		t.Errorf("want a plain body with Content-Length, got %v %q", resp.TransferEncoding, resp.Header.Get("Content-Length"))
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("no CORS header")
	}
	if !json.Valid(body) {
		t.Errorf("body isn't JSON: %s", body)
	}
}

func TestNoticeText(t *testing.T) {
	link := infoLink{
		Subtitle: "Karlsruhe: Bauarbeiten &amp; mehr",
		HTMLText: "<p>(VBK)<br>Bauarbeiten &amp; mehr</p><p>Haltestellen &bdquo;A&ldquo; und &quot;B&quot;; dazu &hellip; " +
			"<strong>Umlei</strong>tung</p><ul><li>&bull; Eins</li><li>Zwei</li></ul><p>__________</p>",
	}
	summary, text := noticeText(link, 300)
	if summary != "Karlsruhe: Bauarbeiten & mehr" {
		t.Errorf("summary %q", summary)
	}
	if want := "Haltestellen 'A' und 'B', dazu ... Umleitung. Eins. Zwei"; text != want {
		t.Errorf("text %q, want %q", text, want)
	}
	// 40 in all: 29 + ": " leaves 9, but at least 20, cut at a word
	if _, text := noticeText(link, 40); text != "Haltestellen 'A'..." {
		t.Errorf("shortened %q", text)
	}
	if s := shorten("äöü äöü äöü äöü", 10); s != "äöü äöü..." {
		t.Errorf("shorten counts bytes, not characters: %q", s)
	}
}

func TestValidityNow(t *testing.T) {
	var in info
	json.Unmarshal([]byte(`{"timestamps":{"validity":[
		{"from":"2026-12-01T00:00:00Z","to":"2026-12-02T00:00:00Z"},
		{"from":"2026-12-05T00:00:00Z","isOpenEnd":true}]}}`), &in)
	for when, want := range map[string]bool{
		"2026-11-30T23:59:59Z": false, "2026-12-01T00:00:00Z": true, "2026-12-02T00:00:00Z": true,
		"2026-12-03T00:00:00Z": false, "2030-01-01T00:00:00Z": true,
	} {
		now, _ := time.Parse(time.RFC3339, when)
		if _, _, ok := validityNow(&in, now); ok != want {
			t.Errorf("%s: valid %v, want %v", when, ok, want)
		}
	}
	from, until, _ := validityNow(&in, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	if from == nil || *from != "2026-12-05T00:00:00Z" || until != nil {
		t.Errorf("open period: %v %v", from, until)
	}
}

func gtfsZip(t *testing.T, files map[string]string) []byte {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for name, content := range files {
		w, _ := z.Create(name)
		io.WriteString(w, content)
	}
	z.Close()
	return b.Bytes()
}

// like KVV's: stations are "P" + DHID, with their platforms as children
const testStops = "stop_id,stop_name,stop_lat,stop_lon,location_type,parent_station\r\n" +
	"Pde:08212:1011,KA Marktplatz (Pyramide U),49.009,8.403,1,\r\n" +
	"de:08212:1011:1:1,KA Marktplatz (Pyramide U),49.009,8.403,,Pde:08212:1011\r\n" +
	"de:08212:1011:2:2,KA Marktplatz (Pyramide U),49.009,8.403,,Pde:08212:1011\r\n" +
	"Pde:08212:1003,KA Marktplatz (Kaiserstraße U),49.009,8.404,1,\r\n" +
	"de:08212:1003:1:1,KA Marktplatz (Kaiserstraße U),49.009,8.404,,Pde:08212:1003\r\n" +
	"de:08212:1003:2:2,KA Marktplatz (Kaiserstraße U),49.009,8.404,,Pde:08212:1003\r\n" +
	"de:08212:1003:3:3,KA Marktplatz (Kaiserstraße U),49.009,8.404,,Pde:08212:1003\r\n" +
	"Pde:08212:37,KA Europaplatz/Postgalerie (U),49.010,8.395,1,\r\n" +
	"Pde:08212:17,Durlach Schlossplatz,48.999,8.474,1,\r\n" +
	"Pde:08212:31,KA Schloss Gottesaue/Musikhochschule,49.004,8.421,1,\r\n" +
	"Pde:08212:503,KA Mühlburger Tor (Grashofstraße),49.009,8.387,1,\r\n" +
	"Pde:08212:52,KA Mühlburg Bahnhof,49.008,8.364,1,\r\n" +
	"Pde:08215:1231,Ettlingen Stadt,48.940,8.408,1,\r\n" +
	"Pde:08212:90,Karlsruhe Hauptbahnhof,48.994,8.400,1,\r\n" +
	"Pde:08231:11,Pforzheim ZOB / Hbf,48.893,8.703,1,\r\n"

func TestGTFSFeed(t *testing.T) {
	feed := gtfsZip(t, map[string]string{
		"routes.txt": "\uFEFFroute_id,agency_id,route_short_name,route_long_name,route_type,route_color,route_text_color\r\n" +
			"1,02,2,,0,0069B9,FFFFFF\r\n" +
			"2,01,E,,2,00975f,FFFFFF\r\n" +
			"3,02,E,,0,e30613,FFFFFF\r\n" +
			"4,03,RE 1,,2,,\r\n" +
			"5,04,50,\"Bus, mit Komma\",700,91268f,\r\n",
		"stops.txt": testStops,
	})
	modified := "Fri, 27 Nov 2026 15:40:51 GMT"
	var downloads, notModified int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-Modified-Since") == modified {
			notModified++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		downloads++
		w.Header().Set("Last-Modified", modified)
		w.Write(feed)
	}))
	defer srv.Close()
	dir := t.TempDir()
	// colors.json from before 2026-11 has no stations: not used
	os.WriteFile(filepath.Join(dir, "colors.json"), []byte(`{"lastModified":"`+modified+`","routes":[]}`), 0o644)
	g := newGTFSFeed(srv.URL, dir, time.Hour, "test")
	if got := g.search("Markt", 10); got == nil || len(got) != 0 {
		t.Errorf("before the first download: %v, want []", got)
	}
	if err := g.update(context.Background()); err != nil {
		t.Fatal(err)
	}
	check := func(g *gtfsFeed) {
		t.Helper()
		for _, tc := range []struct {
			name, product string
			want          *lineColor
		}{
			{"2", "tram", &lineColor{"#ffffff", "#0069b9"}},
			{"2", "bus", &lineColor{"#ffffff", "#0069b9"}}, // the only "2"
			{"E", "suburban", &lineColor{"#ffffff", "#00975f"}},
			{"E", "tram", &lineColor{"#ffffff", "#e30613"}},
			{"E", "bus", nil}, // which one?
			{"RE1", "regional", nil},
			{"50", "bus", &lineColor{"#ffffff", "#91268f"}}, // extended type 700
		} {
			if got := g.get(tc.name, tc.product); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%s %s: %v, want %v", tc.name, tc.product, got, tc.want)
			}
		}
		got := g.search("Markt", 10)
		want := []stopOut{
			{"stop", "de:08212:1003", "KA Marktplatz (Kaiserstraße U)"}, // more platforms
			{"stop", "de:08212:1011", "KA Marktplatz (Pyramide U)"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("search Markt: %v", got)
		}
	}
	check(g)
	// a restart: from the file, then only a check for a new feed
	g2 := newGTFSFeed(srv.URL, dir, time.Hour, "test")
	check(g2)
	if err := g2.update(context.Background()); err != nil {
		t.Fatal(err)
	}
	check(g2)
	if downloads != 1 || notModified != 1 {
		t.Errorf("%d downloads, %d not modified, want 1 and 1", downloads, notModified)
	}
}

func testIndex(t *testing.T) *stationIndex {
	z, err := zip.NewReader(bytes.NewReader(gtfsZip(t, map[string]string{"stops.txt": testStops})),
		int64(len(gtfsZip(t, map[string]string{"stops.txt": testStops}))))
	if err != nil {
		t.Fatal(err)
	}
	stations, err := readStations(z)
	if err != nil {
		t.Fatal(err)
	}
	return newStationIndex(stations)
}

// the cases from setting up kvv.a6n.de, 2026-11-30
func TestStationSearch(t *testing.T) {
	idx := testIndex(t)
	names := func(q string) []string {
		var out []string
		for _, s := range idx.search(q, 10) {
			out = append(out, s.Name)
		}
		return out
	}
	for q, want := range map[string][]string{
		"Markt":            {"KA Marktplatz (Kaiserstraße U)", "KA Marktplatz (Pyramide U)"},
		"Marktplatz":       {"KA Marktplatz (Kaiserstraße U)", "KA Marktplatz (Pyramide U)"},
		"Karlsruhe, Markt": {"KA Marktplatz (Kaiserstraße U)", "KA Marktplatz (Pyramide U)"},
		"markt pyr":        {"KA Marktplatz (Pyramide U)"},
		"Euro":             {"KA Europaplatz/Postgalerie (U)"},
		"Europ":            {"KA Europaplatz/Postgalerie (U)"},
		"Schloss":          {"Durlach Schlossplatz", "KA Schloss Gottesaue/Musikhochschule"},
		"Schloß":           {"Durlach Schlossplatz", "KA Schloss Gottesaue/Musikhochschule"},
		"Schlossp":         {"Durlach Schlossplatz"},
		"durlach schl":     {"Durlach Schlossplatz"},
		"Mühlburg":         {"KA Mühlburg Bahnhof", "KA Mühlburger Tor (Grashofstraße)"},
		"Muehlb":           {"KA Mühlburg Bahnhof", "KA Mühlburger Tor (Grashofstraße)"},
		"muhlburger":       {"KA Mühlburger Tor (Grashofstraße)"},
		// part of a word: after the ones that start with it, here none
		"platz": {"KA Marktplatz (Kaiserstraße U)", "KA Marktplatz (Pyramide U)",
			"Durlach Schlossplatz", "KA Europaplatz/Postgalerie (U)"},
		"Karlsruhe Hbf":       {"Karlsruhe Hauptbahnhof"},
		"Pforzheim Hauptbahn": {"Pforzheim ZOB / Hbf"},
		"Vine":                nil, // Berlin's U Vinetastr. isn't KVV's
		"Vinet":               nil,
		"pl":                  nil, // too short for part of a word
		", ":                  nil,
	} {
		if got := names(q); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %q, want %q", q, got, want)
		}
	}
	if got := idx.search("Ettlingen", 10); len(got) != 1 || got[0].ID != "de:08215:1231" {
		t.Errorf("Ettlingen: %v, want the DHID without the P", got)
	}
	if got := idx.search("KA", 3); len(got) != 3 {
		t.Errorf("KA with n=3: %d results", len(got))
	}
}

func TestReadStationsWithoutStations(t *testing.T) {
	// a feed whose stops have no parent stations: the stops themselves
	b := gtfsZip(t, map[string]string{"stops.txt": "stop_id,stop_name\n1234,Bahnhof\n1235,Markt\n"})
	z, _ := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	stations, err := readStations(z)
	if err != nil || !reflect.DeepEqual(stations, []station{{"1234", "Bahnhof", 0}, {"1235", "Markt", 0}}) {
		t.Errorf("%v %v", stations, err)
	}
}

type fakeStops struct{ idx *stationIndex }

func (f fakeStops) search(q string, n int) []stopOut { return f.idx.search(q, n) }

func (f fakeStops) stop(id string) (stopOut, bool) { return f.idx.stop(id) }

// /stops/<id>, for the web UI to show the configured station's name
func TestStop(t *testing.T) {
	p, _ := newTestProxy(t)
	p.stops = fakeStops{testIndex(t)}
	for _, path := range []string{"/stops/de:08212:1011", "/stops/de:08212:1011/", "/single/stops/de:08212:1011"} {
		code, body := get(t, p, path)
		var got stopOut
		json.Unmarshal(body, &got)
		if code != 200 || got != (stopOut{"stop", "de:08212:1011", "Marktplatz (Pyramide U)"}) {
			t.Errorf("%s: status %d: %s", path, code, body)
		}
	}
	for _, path := range []string{"/stops/de:08212:9999", "/stops/7001011", "/stops/de:08212:1011/foo"} {
		if code, body := get(t, p, path); code != 404 {
			t.Errorf("%s: status %d: %s, want 404", path, code, body)
		}
	}
	p.stops = noGTFS{}
	if code, _ := get(t, p, "/stops/de:08212:1011"); code != 404 {
		t.Errorf("without GTFS: status %d, want 404", code)
	}
}

func TestLocationsFromGTFS(t *testing.T) {
	p, _ := newTestProxy(t)
	p.stops = fakeStops{testIndex(t)}
	code, body := get(t, p, "/locations?query=Schlossp&results=10&addresses=false&poi=false")
	var got []stopOut
	json.Unmarshal(body, &got)
	if code != 200 || !reflect.DeepEqual(got, []stopOut{{"stop", "de:08212:17", "Durlach Schlossplatz"}}) {
		t.Errorf("status %d: %s", code, body)
	}
	// shown without "KA ", found with "Karlsruhe"
	code, body = get(t, p, "/locations?query=Karlsruhe%2C+Markt")
	got = nil
	json.Unmarshal(body, &got)
	want := []stopOut{{"stop", "de:08212:1003", "Marktplatz (Kaiserstraße U)"}, {"stop", "de:08212:1011", "Marktplatz (Pyramide U)"}}
	if code != 200 || !reflect.DeepEqual(got, want) {
		t.Errorf("status %d: %s", code, body)
	}
	// without GTFS data: nothing, not an error
	p.stops = noGTFS{}
	if code, body := get(t, p, "/locations?query=Markt"); code != 200 || string(body) != "[]" {
		t.Errorf("without GTFS: status %d: %s", code, body)
	}
	// the station's DHID works for the departures
	if code, _ := get(t, p, "/stops/de:08212:17/departures"); code != 200 {
		t.Errorf("departures by DHID: status %d", code)
	}
}

func TestAccessLog(t *testing.T) {
	p, _ := newTestProxy(t)
	p.cfg.accessLog = true
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	r := httptest.NewRequest("GET", "/stops/7000090/departures?results=2", nil)
	r.Proto = "HTTP/1.0"
	r.Header.Set("User-Agent", "compat")
	r.Header.Set("X-Real-IP", "192.168.1.5")
	p.ServeHTTP(httptest.NewRecorder(), r)
	get(t, p, "/nope")
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	var access []string
	for _, l := range lines {
		if strings.Contains(l, `"GET `) {
			access = append(access, l)
		}
	}
	if len(access) != 2 {
		t.Fatalf("access log:\n%s", buf.String())
	}
	for _, want := range []string{"192.168.1.5 via 192.0.2.1:1234", `"GET /stops/7000090/departures?results=2 HTTP/1.0" 200 `, ` B `, ` ms "compat"`} {
		if !strings.Contains(access[0], want) {
			t.Errorf("%q lacks %q", access[0], want)
		}
	}
	if !strings.Contains(access[1], `"GET /nope HTTP/1.1" 404 `) {
		t.Errorf("%q", access[1])
	}
	// off: nothing
	buf.Reset()
	p.cfg.accessLog = false
	get(t, p, "/nope")
	if strings.Contains(buf.String(), "/nope") {
		t.Errorf("logged with -access-log=false: %s", buf.String())
	}
}

func TestShortName(t *testing.T) {
	p, _ := newTestProxy(t)
	for name, want := range map[string]string{
		"KA Marktplatz (Pyramide U)":  "Marktplatz (Pyramide U)",
		"Karlsruhe, Europaplatz":      "Europaplatz",
		"Karlsruhe Hauptbahnhof":      "Hauptbahnhof",
		"Karlsruhe-Durlach":           "Karlsruhe-Durlach", // a place of its own
		"Karlsruhe":                   "Karlsruhe",         // nothing would be left
		"KA ":                         "KA ",
		"Kaiserstraße":                "Kaiserstraße",
		"Durlach Schlossplatz":        "Durlach Schlossplatz",
		"Ettlingen, Karlsruhe Straße": "Ettlingen, Karlsruhe Straße", // only at the start
	} {
		if got := p.shortName(name); got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
	p.cfg.namePrefixes = nil
	if got := p.shortName("KA Marktplatz"); got != "KA Marktplatz" {
		t.Errorf("without prefixes: %q", got)
	}
}

func TestHealth(t *testing.T) {
	p, efa := newTestProxy(t)
	p.cfg.accessLog = true
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	code, body := get(t, p, "/health")
	if code != 200 || string(body) != "ok\n" {
		t.Errorf("status %d: %q", code, body)
	}
	if len(efa.requests) != 0 {
		t.Errorf("/health asked EFA")
	}
	if strings.Contains(buf.String(), "/health") {
		t.Errorf("a healthy check is logged: %s", buf.String())
	}

	srv := httptest.NewServer(p)
	defer srv.Close()
	listen := srv.Listener.Addr().String() // 127.0.0.1:<port>
	if err := healthCheck(listen); err != nil {
		t.Errorf("healthy proxy: %v", err)
	}
	_, port, _ := net.SplitHostPort(listen)
	if err := healthCheck(":" + port); err != nil {
		t.Errorf("-listen :%s: %v", port, err)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "broken", 500)
	}))
	defer bad.Close()
	if err := healthCheck(bad.Listener.Addr().String()); err == nil {
		t.Errorf("500 counts as healthy")
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	addr := closed.Listener.Addr().String()
	closed.Close()
	if err := healthCheck(addr); err == nil {
		t.Errorf("a closed port counts as healthy")
	}
	if err := healthCheck("no-port"); err == nil {
		t.Errorf("a bad -listen counts as healthy")
	}
}

func TestGTFSRetry(t *testing.T) {
	g := &gtfsFeed{interval: 24 * time.Hour}
	if d := g.nextUpdate(nil); d != 24*time.Hour {
		t.Errorf("after success: %v", d)
	}
	if d := g.nextUpdate(errors.New("down")); d != retryInterval {
		t.Errorf("after failure: %v", d)
	}
	g.interval = time.Minute
	if d := g.nextUpdate(errors.New("down")); d != time.Minute {
		t.Errorf("a short interval stays: %v", d)
	}
}

func TestWhenRange(t *testing.T) {
	p, _ := newTestProxy(t)
	for when, code := range map[time.Duration]int{
		-30 * time.Minute: 200, 10 * time.Hour: 200,
		-2 * time.Hour: 400, 72 * time.Hour: 400,
	} {
		target := "/stops/7000090/departures?when=" + itoa(fixtureNow.Add(when).Unix())
		if got, body := get(t, p, target); got != code {
			t.Errorf("when %v: status %d, want %d: %s", when, got, code, body)
		}
	}
}

// TestEFARequestLimit checks that no more than maxEFARequests requests to
// EFA run at once, and that a request waiting for its turn can be cancelled.
func TestEFARequestLimit(t *testing.T) {
	var mu sync.Mutex
	running, peak := 0, 0
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		running++
		peak = max(peak, running)
		mu.Unlock()
		<-release
		mu.Lock()
		running--
		mu.Unlock()
		io.WriteString(w, "{}")
	}))
	defer srv.Close()
	c := &efaClient{base: srv.URL, http: srv.Client(), sem: make(chan struct{}, maxEFARequests)}
	var wg sync.WaitGroup
	for i := 0; i < 3*maxEFARequests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var v struct{}
			c.get(context.Background(), "X", url.Values{}, &v)
		}()
	}
	time.Sleep(200 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := c.get(ctx, "X", url.Values{}, new(struct{})); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a waiting request: %v", err)
	}
	close(release)
	wg.Wait()
	if peak > maxEFARequests {
		t.Errorf("%d requests at once, max %d", peak, maxEFARequests)
	}
}
