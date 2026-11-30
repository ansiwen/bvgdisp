// Command efa-proxy serves the departures of an EFA server in the format
// that bvgdisp reads.
//
// EFA is the journey planner by Mentz that KVV (Karlsruhe) and EFA-BW
// (Baden-Württemberg) run. efa-proxy translates its departure monitor into
// the subset of the transport.rest (hafas-rest-api) format that bvgdisp
// parses, over plain HTTP and small enough for the device:
//
//	GET /stops/<id>/departures?results=14&duration=600&when=<epoch>&bus=false
//	GET /single/stops/<id>/departures?...  without the assigned stops
//	GET /locations?query=<name>            stop search, for bvgdisp's web UI
//	GET /stops/<id>                        a station's name, for the web UI
//	GET /health                            "ok", for the container's health check
//
// <id> is EFA's numeric stop ID, eg. 7001011 for Karlsruhe Marktplatz
// (Pyramide U), or its DHID, eg. de:08212:1011.
//
// The departure monitor leaves out when its notices are valid, so they are
// looked up one by one with the ADDINFO request, and the ticker shows only
// the ones valid now. Line colors and the stations for /locations come
// from the GTFS feed of the transport association (-gtfs-url). See
// README.md.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // for efaZone, also without a zoneinfo on the host
)

const (
	kvvEFA  = "https://projekte.kvv-efa.de/sl3-alone"
	kvvGTFS = "https://projekte.kvv-efa.de/GTFS/google_transit.zip"
)

// efaZone is the time zone of itdDate and itdTime in EFA requests.
var efaZone = mustLoadLocation("Europe/Berlin")

func mustLoadLocation(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

type config struct {
	efaURL    string
	timeout   time.Duration
	cacheTTL  time.Duration
	infoTTL   time.Duration
	limit     int
	maxText   int
	userAgent string
	verbose   bool // log EFA's requests
	accessLog bool
	// removed from the start of station names, see shortName()
	namePrefixes []string
}

type proxy struct {
	cfg     config
	efa     *efaClient
	dm      *ttlCache[dmKey, *dmResponse]
	notices *notices
	colors  colorSource
	stops   stopSource
	now     func() time.Time
}

func newProxy(cfg config, colors colorSource, stops stopSource) *proxy {
	efa := &efaClient{base: strings.TrimRight(cfg.efaURL, "/"), userAgent: cfg.userAgent,
		http: &http.Client{Timeout: cfg.timeout}, verbose: cfg.verbose,
		sem: make(chan struct{}, maxEFARequests)}
	return &proxy{
		cfg: cfg, efa: efa,
		dm:      newTTLCache[dmKey, *dmResponse](cfg.cacheTTL),
		notices: newNotices(efa, cfg.infoTTL, min(cfg.timeout, 5*time.Second)),
		colors:  colors,
		stops:   stops,
		now:     time.Now,
	}
}

type httpError struct {
	code int
	msg  string
}

func (e httpError) Error() string { return e.msg }

var stopIDRe = regexp.MustCompile(`^[\w:.-]{1,64}$`)

// statusWriter remembers the status and size of a response, for the
// access log.
type statusWriter struct {
	http.ResponseWriter
	status, size int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.size += n
	return n, err
}

// client returns the client's address for the log: behind a reverse proxy
// like nginx, the one it passes on, and the proxy's.
func client(r *http.Request) string {
	if ip := r.Header.Get("X-Real-IP"); ip != "" {
		return ip + " via " + r.RemoteAddr
	}
	if f := r.Header.Get("X-Forwarded-For"); f != "" {
		first, _, _ := strings.Cut(f, ",")
		return strings.TrimSpace(first) + " via " + r.RemoteAddr
	}
	return r.RemoteAddr
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p.cfg.accessLog {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		w = sw
		// eg. 192.168.1.5 via 127.0.0.1:41234 "GET /stops/7001011/departures?... HTTP/1.0"
		// 200 2683 B 312 ms "compat" (bvgdisp's User-Agent)
		defer func() {
			// the container's health check, every 30 s, only when it fails
			if r.URL.Path == "/health" && sw.status == http.StatusOK {
				return
			}
			log.Printf("%s \"%s %s %s\" %d %d B %d ms %q", client(r), r.Method, r.URL.RequestURI(),
				r.Proto, sw.status, sw.size, time.Since(start).Milliseconds(), r.UserAgent())
		}()
	}
	switch r.Method {
	case http.MethodOptions: // CORS preflight
		p.send(w, http.StatusNoContent, "", nil)
		return
	case http.MethodGet, http.MethodHead:
	default:
		p.sendJSON(w, r, http.StatusMethodNotAllowed, map[string]string{"error": "only GET"})
		return
	}
	v, err := p.route(r)
	if err != nil {
		var he httpError
		if !errors.As(err, &he) {
			// EFA is unreachable, or sent something odd
			log.Printf("%s: %v", r.URL, err)
			he = httpError{http.StatusBadGateway, "EFA request failed"}
		}
		p.sendJSON(w, r, he.code, map[string]string{"error": he.msg})
		return
	}
	if s, ok := v.(string); ok {
		p.send(w, http.StatusOK, "text/plain; charset=utf-8", []byte(s))
		return
	}
	p.sendJSON(w, r, http.StatusOK, v)
}

func (p *proxy) route(r *http.Request) (any, error) {
	q := r.URL.Query()
	path, single := strings.CutPrefix(r.URL.Path, "/single")
	if single && path == "" {
		path = "/"
	}
	switch {
	case path == "/":
		return fmt.Sprintf(about, p.cfg.efaURL), nil
	case path == "/health":
		// that the proxy answers, without asking EFA: an EFA outage isn't a
		// reason to restart it
		return "ok\n", nil
	case path == "/locations" || path == "/locations/":
		// as hafas-rest-api's, eg. vbb-rest's, but only stops: bvgdisp's
		// web UI asks with addresses=false&poi=false anyway
		query := strings.TrimSpace(q.Get("query"))
		if query == "" {
			return nil, httpError{400, "query is missing"}
		}
		results, err := number(q.Get("results"), "results", 10, 1, 50)
		if err != nil {
			return nil, err
		}
		return p.locations(query, results), nil
	case strings.HasPrefix(path, "/stops/"):
		stop, ok := strings.CutSuffix(strings.TrimSuffix(path[len("/stops/"):], "/"), "/departures")
		if !ok {
			// /stops/<id>: the station's name, for bvgdisp's web UI
			if !stopIDRe.MatchString(stop) {
				break
			}
			return p.stop(stop)
		}
		if !stopIDRe.MatchString(stop) {
			return nil, httpError{400, "bad stop id"}
		}
		dq := depQuery{stop: stop, single: single, products: map[string]bool{}}
		var err error
		if dq.when, err = parseWhen(q.Get("when")); err != nil {
			return nil, err
		}
		// each minute of when is a request to EFA of its own, so far-off
		// values would only fill the cache. bvgdisp sends at most 10 h ahead.
		if now := p.now(); dq.when != nil && (dq.when.Before(now.Add(-time.Hour)) || dq.when.After(now.Add(48*time.Hour))) {
			return nil, httpError{400, "when must be within 48 hours"}
		}
		if dq.results, err = number(q.Get("results"), "results", 10, 1, 50); err != nil {
			return nil, err
		}
		minutes, err := number(q.Get("duration"), "duration", 10, 1, 24*60)
		if err != nil {
			return nil, err
		}
		dq.duration = time.Duration(minutes) * time.Minute
		for _, prod := range products {
			dq.products[prod] = boolParam(q.Get(prod))
		}
		return p.departures(r.Context(), dq)
	}
	return nil, httpError{404, "not found"}
}

const about = `bvgdisp EFA proxy: departures from %s in the transport.rest format.

GET /stops/<id>/departures?results=14&duration=600&when=<epoch>&bus=false
GET /single/stops/<id>/departures?...  only this stop, not its assigned ones
GET /locations?query=<name>
GET /stops/<id>
GET /health
`

func boolParam(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "false", "0", "no", "off":
		return false
	}
	return true
}

func number(v, name string, def, lo, hi int) (int, error) {
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, httpError{400, name + " must be a number"}
	}
	return max(lo, min(hi, n)), nil
}

// parseWhen takes epoch seconds, which bvgdisp sends, or ISO 8601.
func parseWhen(v string) (*time.Time, error) {
	if v == "" {
		return nil, nil
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		t := time.Unix(int64(f), 0)
		return &t, nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if t, err := time.ParseInLocation(layout, v, efaZone); err == nil {
			return &t, nil
		}
	}
	return nil, httpError{400, "when must be epoch seconds or ISO 8601"}
}

func (p *proxy) sendJSON(w http.ResponseWriter, r *http.Request, code int, v any) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // "<->" in notices, not "<->"
	if pretty := r.URL.Query().Get("pretty"); pretty != "" && boolParam(pretty) {
		enc.SetIndent("", "  ")
	}
	// without pretty no whitespace: it takes up room in the device's buffer
	if err := enc.Encode(v); err != nil {
		log.Printf("encoding the response: %v", err)
		code = http.StatusInternalServerError
		b.Reset()
		b.WriteString(`{"error":"internal error"}`)
	}
	p.send(w, code, "application/json; charset=utf-8", bytes.TrimRight(b.Bytes(), "\n"))
}

func (p *proxy) send(w http.ResponseWriter, code int, ctype string, body []byte) {
	h := w.Header()
	if ctype != "" {
		h.Set("Content-Type", ctype)
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	// for the /locations search in bvgdisp's web UI, on another origin
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Headers", "*")
	h.Set("Cache-Control", "no-store")
	// net/http also sends Date, which sets bvgdisp's clock. To bvgdisp's
	// HTTP/1.0 requests it answers with HTTP/1.0: no chunked body.
	w.WriteHeader(code)
	w.Write(body)
}

// healthCheck asks the proxy listening on listen, eg. ":8080", for /health.
func healthCheck(listen string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort(host, port) + "/health")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	return nil
}

func defaultCacheDir() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "bvgdisp-efa-proxy")
}

func main() {
	var cfg config
	listen := flag.String("listen", ":8080", "address to listen on")
	flag.StringVar(&cfg.efaURL, "efa-url", kvvEFA, "EFA base URL, without the request name")
	gtfsURL := flag.String("gtfs-url", kvvGTFS, "GTFS feed for the line colors and the stop search, empty for none")
	gtfsInterval := flag.Duration("gtfs-interval", 24*time.Hour, "how often to check for a new GTFS feed")
	cacheDir := flag.String("cache-dir", defaultCacheDir(), "where to keep the GTFS data, empty for nowhere")
	flag.DurationVar(&cfg.cacheTTL, "cache-ttl", 30*time.Second, "how long to reuse a departure monitor response")
	flag.DurationVar(&cfg.infoTTL, "info-ttl", 10*time.Minute, "how long to reuse a looked up notice")
	flag.IntVar(&cfg.limit, "limit", 40, "departures to ask EFA for, before filtering")
	// bvgdisp shows the ticker for 45 s, about 1350 px or 300 characters,
	// and continues a longer message the next time; its buffer holds 4096 px
	flag.IntVar(&cfg.maxText, "max-text", 300, "characters of a ticker message, summary included (max. 900)")
	flag.DurationVar(&cfg.timeout, "timeout", 10*time.Second, "how long to wait for EFA (bvgdisp waits 20 s for us)")
	flag.StringVar(&cfg.userAgent, "user-agent", "bvgdisp-efa-proxy/1.0 (+https://github.com/ansiwen/bvgdisp)", "User-Agent for EFA and GTFS requests")
	flag.BoolVar(&cfg.accessLog, "access-log", true, "log every request to the proxy")
	namePrefixes := flag.String("name-prefixes", "Karlsruhe, |Karlsruhe |KA ",
		"removed from the start of station names, separated by |, the first that fits; empty for none")
	flag.BoolVar(&cfg.verbose, "v", false, "also log every request to EFA")
	health := flag.Bool("health", false, "check that the proxy on -listen answers, exit with 0 if so, else 1: for the container's HEALTHCHECK")
	flag.Parse()
	if *health {
		if err := healthCheck(*listen); err != nil {
			fmt.Fprintln(os.Stderr, "unhealthy:", err)
			os.Exit(1)
		}
		return
	}
	cfg.maxText = max(40, min(cfg.maxText, 900))
	cfg.limit = max(1, cfg.limit)
	for _, prefix := range strings.Split(*namePrefixes, "|") {
		if prefix != "" {
			cfg.namePrefixes = append(cfg.namePrefixes, prefix)
		}
	}

	var colors colorSource = noGTFS{}
	var stops stopSource = noGTFS{}
	if *gtfsURL != "" {
		feed := newGTFSFeed(*gtfsURL, *cacheDir, *gtfsInterval, cfg.userAgent)
		go feed.run()
		colors, stops = feed, feed
	}
	srv := &http.Server{
		Addr:              *listen,
		Handler:           newProxy(cfg, colors, stops),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Printf("listening on %s, EFA %s", *listen, cfg.efaURL)
	log.Fatal(srv.ListenAndServe())
}
