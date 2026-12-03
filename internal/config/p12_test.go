package config

import "testing"

// A stored profile written before P12 has no usenet_score: it reads as the default 200, not 0.
// usenet.movies, usenet.tv and usenet.anime default to on, and the TV feed to every 15 minutes.
func TestP12Defaults(t *testing.T) {
	cfg, err := Resolve([]byte(`{"quality_scoring":{"movies":{"res_1080p":1000,"min_seeders":25},"tv":{"res_1080p":1000}},
		"usenet":{"daily_query_budget":0},"scheduler":{"enabled":true,"tv_sync":{"enabled":true,"hour":3}}}`), Env{})
	if err != nil {
		t.Fatal(err)
	}
	m, tv := cfg.QualityScoringConfig.MovieWeights(), cfg.QualityScoringConfig.TVWeights()
	if m.Usenet() != DefaultUsenetScore || tv.Usenet() != DefaultUsenetScore || m.Res720p != 0 || tv.Res720p != 0 {
		t.Errorf("usenet_score %d/%d, res_720p %d/%d", m.Usenet(), tv.Usenet(), m.Res720p, tv.Res720p)
	}
	if u := cfg.Usenet; !u.Movies || !u.TV || !u.Anime {
		t.Errorf("usenet switches %+v", u)
	}
	if f := cfg.Scheduler.TVFeed; !f.Enabled || f.IntervalMinutes != 15 {
		t.Errorf("tv_feed %+v", f)
	}
	off, _ := Resolve([]byte(`{"usenet":{"tv":false},"quality_scoring":{"tv":{"usenet_score":0}}}`), Env{})
	if off.Usenet.TV || !off.Usenet.Anime || off.QualityScoringConfig.TVWeights().Usenet() != 0 {
		t.Errorf("explicit values: %+v, usenet_score %d", off.Usenet, off.QualityScoringConfig.TVWeights().Usenet())
	}
	next, err := cfg.Patch([]byte(`{"quality_scoring":{"tv":{"res_720p":500}}}`))
	if err != nil || next.QualityScoringConfig.TVWeights().Res720p != 500 || next.QualityScoringConfig.TVWeights().Usenet() != DefaultUsenetScore {
		t.Errorf("patch: %+v %v", next.QualityScoringConfig.TV, err)
	}
}
