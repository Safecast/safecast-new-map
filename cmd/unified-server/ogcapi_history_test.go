package main

import (
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestParseOGCDatetime(t *testing.T) {
	d := func(s string) time.Time { v, _ := time.Parse(time.RFC3339, s); return v }
	cases := []struct {
		in       string
		from, to string // "" = open
		wantErr  bool
	}{
		{in: ""},
		{in: "2024-01-01", from: "2024-01-01T00:00:00Z", to: "2024-01-01T23:59:59Z"},
		{in: "2024-01-01/2024-06-30", from: "2024-01-01T00:00:00Z", to: "2024-06-30T23:59:59Z"},
		{in: "../2024-06-30", to: "2024-06-30T23:59:59Z"},
		{in: "2024-01-01T10:00:00Z/..", from: "2024-01-01T10:00:00Z"},
		{in: "2024-06-30/2024-01-01", wantErr: true},
		{in: "garbage", wantErr: true},
	}
	for _, c := range cases {
		from, to, err := parseOGCDatetime(c.in)
		if (err != nil) != c.wantErr {
			t.Fatalf("%q: err=%v wantErr=%v", c.in, err, c.wantErr)
		}
		if c.wantErr {
			continue
		}
		check := func(name string, got *time.Time, want string) {
			if want == "" {
				if got != nil {
					t.Errorf("%q: %s = %v, want open", c.in, name, got)
				}
				return
			}
			if got == nil || !got.Equal(d(want)) {
				t.Errorf("%q: %s = %v, want %s", c.in, name, got, want)
			}
		}
		check("from", from, c.from)
		check("to", to, c.to)
	}
}

func TestParseOGCHistoryFilter(t *testing.T) {
	q := url.Values{"track_id": {" a1, b2 ,,"}, "user": {" rob "}, "min_value": {"0.5"}}
	f, err := parseOGCHistoryFilter(q, false, -180, -90, 180, 90)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.trackIDs) != 2 || f.trackIDs[0] != "a1" || f.trackIDs[1] != "b2" {
		t.Errorf("trackIDs = %v", f.trackIDs)
	}
	if f.user != "rob" || f.minValue == nil || *f.minValue != 0.5 || f.maxValue != nil {
		t.Errorf("unexpected filter: %+v", f)
	}
	if _, err := parseOGCHistoryFilter(url.Values{"max_value": {"x"}}, false, 0, 0, 0, 0); err == nil {
		t.Error("expected error for invalid max_value")
	}
	ids := strings.TrimSuffix(strings.Repeat("x,", ogcMaxTrackIDs+1), ",")
	if _, err := parseOGCHistoryFilter(url.Values{"track_id": {ids}}, false, 0, 0, 0, 0); err == nil {
		t.Error("expected error for too many track IDs")
	}
}

func TestUserTrackSubqueryNeverMatchesEmail(t *testing.T) {
	a := &sqlArgs{}
	if s := userTrackSubquery(a, "x"); strings.Contains(strings.ToLower(s), "email") {
		t.Errorf("user filter must not match e-mail: %s", s)
	}
}

func TestOGCNextLinkKeepsFilters(t *testing.T) {
	q := url.Values{"user": {"rob"}, "bbox": {"1,2,3,4"}, "after": {"5"}, "junk": {"x"}}
	got := ogcNextLink("http://h/ogc", "measurements", q, map[string]string{"after": "99"})
	u, _ := url.Parse(got)
	v := u.Query()
	if v.Get("user") != "rob" || v.Get("bbox") != "1,2,3,4" || v.Get("after") != "99" || v.Get("junk") != "" {
		t.Errorf("next link = %s", got)
	}
}

func TestParseMaxSpeed(t *testing.T) {
	f, err := parseOGCHistoryFilter(url.Values{"max_speed": {"55.56"}}, false, 0, 0, 0, 0)
	if err != nil || f.maxSpeed == nil || *f.maxSpeed != 55.56 {
		t.Fatalf("max_speed: %+v %v", f.maxSpeed, err)
	}
	for _, bad := range []string{"0", "-1", "fast"} {
		if _, err := parseOGCHistoryFilter(url.Values{"max_speed": {bad}}, false, 0, 0, 0, 0); err == nil {
			t.Errorf("expected error for max_speed=%s", bad)
		}
	}
}
