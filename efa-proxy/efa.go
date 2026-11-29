package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// efaClient sends requests to an EFA server, eg.
// https://projekte.kvv-efa.de/sl3-alone, and decodes its rapidJSON
// answers. KVV's and EFA-BW's servers both take the XML_* request names.
type efaClient struct {
	base      string
	userAgent string
	http      *http.Client
	verbose   bool
}

func (c *efaClient) get(ctx context.Context, request string, params url.Values, v any) error {
	params.Set("outputFormat", "rapidJSON")
	u := c.base + "/" + request + "?" + params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/json")
	start := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", request, resp.Status)
	}
	// ADDINFO without a filter can be megabytes; nothing we ask for is
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(v); err != nil {
		return fmt.Errorf("%s: %w", request, err)
	}
	if c.verbose {
		log.Printf("EFA %s %d ms", u, time.Since(start).Milliseconds())
	}
	return nil
}

// The parts of EFA's rapidJSON that the proxy reads.

type dmResponse struct {
	Locations []json.RawMessage `json:"locations"`
	// decoded one by one, so that one odd departure doesn't fail them all
	StopEvents []json.RawMessage `json:"stopEvents"`
}

type stopEvent struct {
	DepartureTimePlanned   string          `json:"departureTimePlanned"`
	DepartureTimeEstimated string          `json:"departureTimeEstimated"`
	IsCancelled            bool            `json:"isCancelled"`
	RealtimeStatus         []string        `json:"realtimeStatus"`
	Transportation         *transportation `json:"transportation"`
	Infos                  []info          `json:"infos"`
}

type transportation struct {
	Name             string `json:"name"`
	Number           string `json:"number"`
	DisassembledName string `json:"disassembledName"`
	Product          struct {
		Class *int `json:"class"`
	} `json:"product"`
	Destination struct {
		Name string `json:"name"`
	} `json:"destination"`
}

// info is a notice. The departure monitor's copy has no validity, the one
// from the ADDINFO request has.
type info struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Priority   string `json:"priority"`
	Timestamps struct {
		Creation         string `json:"creation"`
		LastModification string `json:"lastModification"`
		Validity         []struct {
			From      string `json:"from"`
			To        string `json:"to"`
			IsOpenEnd bool   `json:"isOpenEnd"`
		} `json:"validity"`
	} `json:"timestamps"`
	InfoLinks []infoLink `json:"infoLinks"`
}

type infoLink struct {
	Title    string `json:"title"`
	Subtitle string `json:"subtitle"`
	URLText  string `json:"urlText"`
	HTMLText string `json:"htmlText"`
	Content  string `json:"content"`
}

type addinfoResponse struct {
	Infos struct {
		Current []info `json:"current"`
	} `json:"infos"`
}

type stopfinderResponse struct {
	Locations []struct {
		ID           string  `json:"id"`
		Name         string  `json:"name"`
		Type         string  `json:"type"`
		MatchQuality float64 `json:"matchQuality"`
		Properties   struct {
			StopID flexString `json:"stopId"`
		} `json:"properties"`
	} `json:"locations"`
}

// flexString takes a JSON string or number.
type flexString string

func (s *flexString) UnmarshalJSON(b []byte) error {
	var str string
	if err := json.Unmarshal(b, &str); err == nil {
		*s = flexString(str)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*s = flexString(n.String())
	return nil
}

// ttlCache is a map whose entries expire. Two requests that miss at the
// same time both fetch, which is harmless here.
type ttlCache[K comparable, V any] struct {
	ttl        time.Duration
	maxEntries int
	mu         sync.Mutex
	data       map[K]cacheEntry[V]
}

type cacheEntry[V any] struct {
	expires time.Time
	value   V
}

func newTTLCache[K comparable, V any](ttl time.Duration) *ttlCache[K, V] {
	return &ttlCache[K, V]{ttl: ttl, maxEntries: 1000, data: map[K]cacheEntry[V]{}}
}

func (c *ttlCache[K, V]) lookup(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.data[key]
	if !ok || time.Now().After(e.expires) {
		var zero V
		return zero, false
	}
	return e.value, true
}

// put stores value for ttl, or for the cache's ttl if ttl is 0.
func (c *ttlCache[K, V]) put(key K, value V, ttl time.Duration) {
	if ttl == 0 {
		ttl = c.ttl
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.data) >= c.maxEntries {
		for k, e := range c.data {
			if now.After(e.expires) {
				delete(c.data, k)
			}
		}
		if len(c.data) >= c.maxEntries {
			clear(c.data)
		}
	}
	c.data[key] = cacheEntry[V]{now.Add(ttl), value}
}
