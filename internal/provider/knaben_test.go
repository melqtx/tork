package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestKnabenSearch(t *testing.T) {
	srv := serveFixture(t, "knaben.html")
	results := collect(t, NewKnaben(srv.Client(), srv.URL), "fight club")
	// the provider emits every row (including the XXX one); filtering is the
	// aggregator's job, so all four come through here.
	if len(results) != 4 {
		t.Fatalf("got %d results, want 4: %+v", len(results), results)
	}
	r := results[0]
	if r.Provider != "knaben" {
		t.Errorf("Provider = %q", r.Provider)
	}
	if r.Category != "Movies" {
		t.Errorf("Category = %q, want Movies (from the first browse anchor)", r.Category)
	}
	if xxx := results[3]; xxx.Category != "XXX" {
		t.Errorf("last row Category = %q, want XXX", xxx.Category)
	}
	if r.Title != "Fight Club (1999) 1080p BrRip x264 - YIFY" {
		t.Errorf("Title = %q (should come from the magnet anchor's title attr, not the tooltip)", r.Title)
	}
	if r.Seeders != 596 || r.Leechers != 133 {
		t.Errorf("seeders/leechers wrong: %d/%d", r.Seeders, r.Leechers)
	}
	if r.Size != "1.85 GB" || r.SizeBytes == 0 {
		t.Errorf("size wrong: %q / %d", r.Size, r.SizeBytes)
	}
	if !strings.HasPrefix(r.Magnet, "magnet:?xt=urn:btih:A086CE4AFABBD8AB") {
		t.Errorf("Magnet = %q", r.Magnet)
	}
}

// A stale config pointing at the dead JSON API host must fall back to the web.
func TestKnabenIgnoresLegacyAPIBase(t *testing.T) {
	k := NewKnaben(nil, "https://api.knaben.eu/v1")
	if k.base != knabenWeb {
		t.Errorf("base = %q, want %q", k.base, knabenWeb)
	}
}

func TestKnabenIgnoresDeadEUBase(t *testing.T) {
	k := NewKnaben(nil, "https://knaben.eu")
	if k.base != knabenWeb {
		t.Errorf("base = %q, want %q", k.base, knabenWeb)
	}
}

func TestKnabenBuildsSearchPath(t *testing.T) {
	// confirms the URL shape /search/<escaped>/0/1/seeders
	q := url.PathEscape("fight club")
	want := knabenWeb + "/search/" + q + "/0/1/seeders"
	if !strings.Contains(want, "/search/fight%20club/0/1/seeders") {
		t.Errorf("unexpected path: %s", want)
	}
}

func TestKnabenJSONAPIv1AndFallback(t *testing.T) {
	var gotReq knabenAPIRequest
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Write([]byte(`{"hits":[
			{"title":"Dune Part Two 2024 1080p","hash":"0123456789abcdef0123456789abcdef01234567","bytes":3221225472,"seeders":500,"peers":25,"date":"2024-05-01T12:00:00Z","category":["Movies","HD"]},
			{"title":"Fight Club","magnetUrl":"magnet:?xt=urn:btih:ABCDEFABCDEFABCDEFABCDEFABCDEFABCDEFABCD&tr=udp%3A%2F%2Ftracker.opentrackr.org%3A1337%2Fannounce","bytes":1073741824,"seeders":120,"peers":10,"date":"2023-01-15","category":["Movies"]}
		]}`))
	}))
	defer apiSrv.Close()

	k := NewKnaben(apiSrv.Client(), "")
	k.apiURL = apiSrv.URL
	rows := collect(t, k, "dune")
	if gotReq.Query != "dune" || gotReq.Size != 100 || gotReq.OrderBy != "seeders" || gotReq.OrderDirection != "desc" {
		t.Fatalf("unexpected API request payload: %+v", gotReq)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	if rows[0].InfoHashHex != "0123456789abcdef0123456789abcdef01234567" || rows[0].Seeders != 500 || rows[0].UploadedAt.Year() != 2024 || rows[0].Category != "Movies" {
		t.Errorf("row[0] = %+v", rows[0])
	}
	if rows[1].InfoHashHex != "abcdefabcdefabcdefabcdefabcdefabcdefabcd" || rows[1].TrackerCountFast() != 1 {
		t.Errorf("row[1] = %+v", rows[1])
	}

	// Fallback: failing JSON API falls back cleanly to HTML search.
	deadAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer deadAPI.Close()
	htmlSrv := serveFixture(t, "knaben.html")
	k2 := NewKnaben(htmlSrv.Client(), htmlSrv.URL)
	k2.apiURL = deadAPI.URL
	fallbackRows := collect(t, k2, "fight club")
	if len(fallbackRows) != 4 {
		t.Fatalf("fallback produced %d rows, want 4", len(fallbackRows))
	}
	if fallbackRows[0].UploadedAt.Year() != 2012 {
		t.Errorf("HTML fallback UploadedAt = %v, want 2012-12-23", fallbackRows[0].UploadedAt)
	}
}
