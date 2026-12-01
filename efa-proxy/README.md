# efa-proxy

Departures from an **EFA** server, in the format bvgdisp reads. EFA is the journey planner by Mentz that many German transport associations run. The defaults are for **KVV** (Karlsruhe); **EFA-BW** (all of Baden-Württemberg) works too.

efa-proxy turns EFA's departure monitor into the subset of the transport.rest ([hafas-rest-api](https://github.com/public-transport/hafas-rest-api)) format that bvgdisp parses. It answers over plain HTTP, with about 3 KB for 14 departures, so the device needs neither TLS nor a big buffer. It is a small Go program with no dependencies.

## Running it

With Docker, from the GitHub Container Registry, for `amd64`, `arm64` and `arm/v7`:

```sh
docker run -d --name efa-proxy --restart unless-stopped -p 8080:8080 -v efa-cache:/cache ghcr.io/ansiwen/bvgdisp-efa-proxy
```

CI publishes the image when efa-proxy changes on `master`, as `latest` and `sha-<commit>`, and for each tag, under the tag's name. Options go after the image name, eg. `... ghcr.io/ansiwen/bvgdisp-efa-proxy -efa-url https://www.efa-bw.de/mobidata-bw`. To build the image yourself: `docker build -t bvgdisp-efa-proxy efa-proxy`.

Or with Go 1.22 or newer:

```sh
cd efa-proxy && go build && ./efa-proxy -listen :8080
```

Then, in bvgdisp's web interface:

- **API URL**: `http://<server>:8080`.
- **Station Search** searches through the API URL, so it finds KVV's stops now, eg. "Markt" or "Schlossp". The IDs are DHIDs, eg. `de:08212:1011` for Marktplatz (Pyramide U).

Check a stop: `curl 'http://<server>:8080/stops/7001011/departures?results=14&duration=600&pretty=true'`.

### Health check

The image has a `HEALTHCHECK`: every 30 seconds, `/efa-proxy -health` asks the running proxy for `/health`. It only checks that efa-proxy answers, not EFA: an EFA outage is no reason to restart it, and bvgdisp gets a 502 meanwhile. Healthy checks aren't in the access log.

The image has no shell, so a check of your own has to be the exec form, eg. in Docker Compose:

```yaml
    healthcheck:
      test: ["CMD", "/efa-proxy", "-health"]
      interval: 30s
```

With another port (`-listen :9000`), the check needs the same `-listen`: `test: ["CMD", "/efa-proxy", "-health", "-listen", ":9000"]`. `docker run --health-cmd` can't do that, as it always runs the command in a shell.

## Endpoints

| Request | Answer |
|---|---|
| `GET /stops/<id>/departures?results=14&duration=600&when=<epoch>&bus=false` | departures and warnings, as bvgdisp sends it |
| `GET /single/stops/<id>/departures?...` | the same, without EFA's assigned stops (see below) |
| `GET /locations?query=<name>&results=10` | stations, for the web interface's search, like vbb-rest's `/locations` (only stations, see below) |
| `GET /stops/<id>` | the station, for the web interface to show the name of the station that is set (only stations of the search, see below) |
| `GET /health` | `ok`, if efa-proxy runs; for the container's health check |

- **`<id>`** can be the numeric stop ID or the DHID, eg. `de:08212:1011`.
- **`when`** is epoch seconds or ISO 8601; it defaults to now.
- **`duration`** is in minutes.
- **Products** can be filtered with `bus`, `tram`, `subway`, `regional`, `suburban`, `ferry` and `express`, all true by default.
- **`pretty=true`** indents the JSON.
- **`language`**, which bvgdisp sends from its LANGUAGE setting, is ignored: the notices are only in German. KVV and the other operators write them in German only, and EFA's `language=en` translates only the texts EFA makes itself, eg. platform names, not the notices (tested 2026-11 on KVV's and EFA-BW's servers).

**Assigned stops:** like KVV's own departure monitor, EFA adds the departures of the stops it assigns to the one you ask for. Karlsruhe Hauptbahnhof then includes the trams in front of the station, and each of the two Marktplatz stops includes the other. For only the stop itself, add `/single` to the API URL: `http://<server>:8080/single`.

## What it does

- **Departures**
  - They are sorted by their real-time departure, because bvgdisp shows them in the order given.
  - A cancelled departure has `"when": null`, so bvgdisp leaves it out.
  - Line names are short, eg. `S5`, `RE1` or `ICE 266`.
  - Products come from EFA's product class: KVV's S-Bahn lines are `suburban` and long-distance trains are `express`.
- **Warnings**
  - EFA attaches notices to departures but leaves out when they're valid. efa-proxy looks each one up with EFA's ADDINFO request and caches it for 10 minutes. It only passes on the notices valid now, with `validFrom` and `validUntil`.
  - EFA's priorities become transport.rest numbers: `normal` is 100, `high` 150, `veryHigh` 200, `low` 50, `veryLow` 25. bvgdisp shows the highest one of at least 100, so low priorities stay off the ticker.
  - Among notices of the same priority, line notices come first, then the one that affects the most departures shown.
  - The text is converted from HTML to one line, and characters the panel's font lacks are replaced, eg. `„“` with `'`.
  - It is cut at 300 characters (`-max-text`), about one showing of the ticker with bvgdisp's default Warning Duration of 45 seconds.
- **Line colors** come from `routes.txt` in KVV's GTFS feed, which is CC0. The feed is about 35 MB. efa-proxy checks once a day whether it changed, and keeps only what it uses in `-cache-dir`. Until the first download is done, lines have no color, and bvgdisp uses its colors for the product.
- **Station search** (`/locations`) searches the stations in `stops.txt` of the same GTFS feed, so only KVV's.
  - Each word of the query has to be the start of a word of the name ("Markt" finds Marktplatz, "Schlossp" Durlach Schlossplatz), or, from 3 letters on, part of one ("platz"). Case, umlauts and ß don't matter ("Muehlburg", "Schloß"), and "KA" stands for Karlsruhe and "Hbf" for Hauptbahnhof.
  - Matches at the start of a word come first, then stations with more platforms.
  - The IDs are the stations' DHIDs, which EFA takes as stop IDs (checked for 55 of KVV's stations).
  - `/stops/<id>` finds the same stations by their DHIDs, but not by EFA's numeric IDs: for those, the web interface shows only the ID.
  - Before the first download, ie. in the seconds after the first start, or with `-gtfs-url ''`, it finds nothing. EFA's own stop finder isn't used: it only finds whole words ("Markt" finds nothing), and stops all over Europe.
- **Station names** in the search and in the departures' destinations lose the first of `-name-prefixes` they start with, by default `Karlsruhe, `, `Karlsruhe ` and `KA `: "KA Marktplatz (Pyramide U)" becomes "Marktplatz (Pyramide U)". A place of its own like "Karlsruhe-Durlach" stays. The search still finds "Karlsruhe, Markt". For another city, eg. with EFA-BW, set `-name-prefixes 'Stuttgart, |Stuttgart '`, or `-name-prefixes ''` for none.
- **Access log:** every request is logged, with the client, the request, the HTTP version, the status, the size, the time and the User-Agent. bvgdisp's requests are HTTP/1.0 with User-Agent `compat`. Behind a reverse proxy like nginx, the client's address comes from `X-Real-IP` or `X-Forwarded-For`, eg. `192.168.1.5 via 127.0.0.1:41234`. `-access-log=false` turns it off, and `-v` also logs every request to EFA.
- **Caching:** a departure monitor answer is reused for 30 seconds (`-cache-ttl`), so several displays, each fetching every 30 seconds by default (bvgdisp's `FETCH_DELAY`), cost one EFA request per stop and minute.
- **Response time:** EFA requests time out after 10 seconds (`-timeout`), and notice lookups after 5 seconds, in parallel, so that a response stays within bvgdisp's 20-second timeout.

Run `./efa-proxy -h` for all options.

## Other EFA servers

`-efa-url` takes the base URL, without the request name. Without line colors, use `-gtfs-url ''`.

- **KVV** (default): `https://projekte.kvv-efa.de/sl3-alone`. It isn't an official API, but KVV's own website uses it, and so do other projects, eg. KDE's KPublicTransport. It could change without notice.
- **EFA-BW**: `https://www.efa-bw.de/mobidata-bw`. It covers all of Baden-Württemberg, with the same answers. Officially, [MobiData BW](https://mobidata-bw.de/dataset/trias) gives access to it on request (free, by email); it also answered without that in a test. Stop IDs are the same for KVV's stops.

Other EFA servers with `outputFormat=rapidJSON` and the `XML_DM_REQUEST` and `XML_ADDINFO_REQUEST` requests should work too, but haven't been tried.

## Tests

`go test ./...` runs offline. A fake EFA server serves the trimmed EFA responses in `testdata/`.
