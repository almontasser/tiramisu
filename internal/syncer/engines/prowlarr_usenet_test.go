package engines

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"tiramisu/internal/config"
	"tiramisu/internal/prowlarr"
)

// The bridge's private search body must decode as is: the decode is strict, and a refusal
// turns every private search into a 400.
func TestOverridesDecodeTheBridgeBody(t *testing.T) {
	base := SearchConfig{MovieWeights: config.DefaultMovieWeights(), TVWeights: config.DefaultTVWeights()}
	body := `{"movies":{"min_seeders":2,"allow_720p":true},"tv":{"min_seeders":2,"allow_720p":true},"prowlarr":{"extra_tags":["private"]}}`
	cfg, applied, err := ApplyOverrides(base, json.RawMessage(body))
	if err != nil || applied == nil {
		t.Fatalf("applied %v, err %v", applied, err)
	}
	if cfg.MovieWeights.MinSeeders != 2 || cfg.TVWeights.MinSeeders != 2 {
		t.Errorf("min_seeders not applied: movies %d, tv %d", cfg.MovieWeights.MinSeeders, cfg.TVWeights.MinSeeders)
	}
	if !cfg.Allow720pMovies || !cfg.Allow720pTV {
		t.Errorf("allow_720p not kept: %v %v", cfg.Allow720pMovies, cfg.Allow720pTV)
	}
	if len(cfg.ExtraTags) != 1 || cfg.ExtraTags[0] != "private" {
		t.Errorf("extra_tags %v", cfg.ExtraTags)
	}
	if base.MovieWeights.MinSeeders == 2 || base.ExtraTags != nil {
		t.Errorf("the override wrote back into the base config")
	}
	// Other fields keep their value; unknown keys are still refused.
	if cfg.MovieWeights.Res1080p != base.MovieWeights.Res1080p {
		t.Errorf("res_1080p changed")
	}
	for _, bad := range []string{`{"movies":{"bogus":1}}`, `{"prowlarr":{"tags":["x"]}}`, `{"prowlarr":{"extra_tags":[""]}}`} {
		if _, _, err := ApplyOverrides(base, json.RawMessage(bad)); err == nil {
			t.Errorf("%s decoded", bad)
		}
	}
}

// Real Sukebei batch names (stack/migrate/test_bridge_sukebei.py and the bridge's RE_BATCH)
// come out of the release-name parser as a season pack (episode 0) of the season they name,
// season 1 when they name none; a single episode keeps its number. The 720p one is refused by
// the quality gate, not the parser: the 720p tier is the release-selection profile's (P12).
func TestSukebeiBatchNamesParseAsSeasonPacks(t *testing.T) {
	e := &TVGoEngine{weights: config.DefaultTVWeights(), reITA: CompileLanguageRegex(nil, nil), reExclLang: CompileLanguageRegex(nil, nil)}
	for _, tc := range []struct {
		name            string
		season, episode int
	}{
		{"Yoasobi Gurashi! S01 UNCENSORED English Hardsub 1080p", 1, 0},
		{"[VCB-Studio] Harem Camp! 10-bit 1080p HEVC BDRip [Fin]", 1, 0},
		{"Yoasobi Gurashi! [01-08][WEBRip][UNC] 1080p", 1, 0},
		{"Fire in His Fingertips S02 UNCENSORED 1080p", 2, 0},
		{"[Doomdos] - Harem Camp! - S01E08 [Uncensored] [Dub] [1080p OV WEB-DL]", 1, 8},
	} {
		c := e.classifyStream(prowlarr.Stream{Title: tc.name + "\n👤 50", InfoHash: "0123456789abcdef0123456789abcdef01234567"})
		if c == nil || c.Season != tc.season || c.EpisodeNum != tc.episode {
			t.Errorf("%q: got %+v; want S%02d episode %d", tc.name, c, tc.season, tc.episode)
		}
	}
	if c := e.classifyStream(prowlarr.Stream{Title: "Yoasobi Gurashi! S01 UNCENSORED English Hardsub 720p\n👤 50", InfoHash: "x"}); c != nil {
		t.Errorf("720p passed the default profile: %+v", c)
	}
}

// fakeUsenetProwlarr is a Prowlarr with NZBGeek tagged and one release, counting downloads.
func fakeUsenetProwlarr(t *testing.T, downloads *atomic.Int32) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tag":
			fmt.Fprint(w, `[{"id":1,"label":"tiramisu"}]`)
		case "/api/v1/indexer":
			fmt.Fprint(w, `[{"id":1,"name":"NZBgeek","enable":true,"protocol":"usenet","tags":[1],
				"capabilities":{"movieSearchParams":["q","imdbId"],"tvSearchParams":["q","tvdbId","season","ep"]}}]`)
		case "/api/v1/indexerstatus":
			fmt.Fprint(w, `[]`)
		case "/api/v1/search":
			title := "Christmas.with.Snoop.2026.1080p.AMZN.WEB-DL.DDP5.1.H.264-KiTSUNE"
			if r.URL.Query().Get("type") == "tvsearch" {
				title = "Breaking.Bad.S01E01.1080p.BluRay.DD5.1.x264-GRP"
			}
			json.NewEncoder(w).Encode([]map[string]any{{
				"guid": "https://nzbgeek.info/geekseek.php?guid=d665f62cde919a53dc86cfc5d4803986", "title": title,
				"size": 6 << 30, "protocol": "usenet", "indexerId": 1, "indexer": "NZBgeek", "seeders": nil,
				"downloadUrl": srv.URL + "/1/download?apikey=k&link=x",
			}})
		default:
			downloads.Add(1)
			http.Error(w, "no", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A search job lists a Usenet release as a candidate of source "usenet" under the fork's id,
// and never fetches its NZB: each fetch counts a grab.
func TestSearchNeverFetchesAnNZB(t *testing.T) {
	var downloads atomic.Int32
	srv := fakeUsenetProwlarr(t, &downloads)
	cfg := SearchConfig{ProwlarrCfg: prowlarr.ConfigProwlarr{Enabled: true, URL: srv.URL, APIKey: "k", Usenet: true},
		MovieWeights: config.DefaultMovieWeights(), TVWeights: config.DefaultTVWeights()}
	res, err := NewMovieSearcher(cfg).Search(context.Background(), "tt50613830", "Christmas with Snoop", 2026)
	if err != nil {
		t.Fatal(err)
	}
	if downloads.Load() != 0 {
		t.Fatalf("%d downloads during a search", downloads.Load())
	}
	if len(res.Candidates) != 1 {
		t.Fatalf("candidates %+v", res.Candidates)
	}
	c := res.Candidates[0]
	if c.Source != "usenet" || c.Hash != "1a042774b7e6892f29877bf9396ae8e0bbfb8e6b" || c.DownloadURL != "" {
		t.Errorf("candidate %+v", c)
	}
	if !res.Complete || !res.Strict {
		t.Errorf("complete %v strict %v", res.Complete, res.Strict)
	}
	data, _ := json.Marshal(c)
	if !strings.Contains(string(data), `"source":"usenet"`) || strings.Contains(string(data), "apikey") {
		t.Errorf("serialized candidate %s", data)
	}
}
