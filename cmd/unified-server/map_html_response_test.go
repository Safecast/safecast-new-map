package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestMapHTMLNegotiation(t *testing.T) {
	for _, tc := range []struct {
		headers []string
		want    string
	}{
		{nil, "identity"},
		{[]string{"br, deflate"}, "identity"},
		{[]string{"xgzip"}, "identity"},
		{[]string{"br", "GZip; q=0.5"}, "gzip"},
		{[]string{"gzip;q=0, *;q=1"}, "identity"},
		{[]string{"gzip;q=0.1, identity;q=0.8"}, "identity"},
		{[]string{"gzip;q=0.1, identity;q=0"}, "gzip"},
		{[]string{"*;q=0.8"}, "gzip"},
		{[]string{"*;q=0"}, ""},
		{[]string{"identity;q=1, *;q=0"}, "identity"},
		{[]string{"gzip;q=0, identity;q=0"}, ""},
		{[]string{"gzip;q=invalid"}, "identity"},
	} {
		if got := mapHTMLEncoding(tc.headers); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.headers, got, tc.want)
		}
	}
}

func TestMapHTMLResponse(t *testing.T) {
	html := bytes.Repeat([]byte("<p>測定値</p>"), 1024)
	for _, enc := range []string{"gzip", "identity", "*;q=0"} {
		for _, method := range []string{"GET", "HEAD"} {
			t.Run(method+"/"+enc, func(t *testing.T) {
				w := httptest.NewRecorder()
				w.Header().Set("Content-Length", "7")
				w.Header().Set("Cache-Control", "private, no-store")
				w.Header().Set("Vary", "Accept-Language")
				r := httptest.NewRequest(method, "/", nil)
				r.Header.Set("Accept-Encoding", enc)
				if err := writeMapHTML(w, r, html); err != nil {
					t.Fatal(err)
				}
				h := w.Result().Header
				if strings.Join(h.Values("Vary"), ",") != "Accept-Language,Accept-Encoding" || h.Get("Cache-Control") != "private, no-store" {
					t.Fatal(h)
				}
				if method == "HEAD" && w.Body.Len() != 0 {
					t.Fatal("HEAD response has a body")
				}
				if enc == "*;q=0" {
					if w.Code != http.StatusNotAcceptable || w.Body.Len() != 0 || h.Get("Content-Encoding") != "" {
						t.Fatal(w.Code, h)
					}
					return
				}
				if w.Code != 200 || h.Get("Content-Type") != "text/html; charset=utf-8" {
					t.Fatal(w.Code, h)
				}
				var body io.Reader = w.Body
				if enc == "gzip" {
					if h.Get("Content-Length") != "" || h.Get("Content-Encoding") != "gzip" {
						t.Fatal(h)
					}
					if method == "GET" {
						gz, err := gzip.NewReader(body)
						if err != nil {
							t.Fatal(err)
						}
						defer gz.Close()
						body = gz
					}
				} else if h.Get("Content-Encoding") != "" || h.Get("Content-Length") != strconv.Itoa(len(html)) {
					t.Fatal(h)
				}
				if method == "GET" {
					got, err := io.ReadAll(body)
					if err != nil || !bytes.Equal(got, html) {
						t.Fatal("body mismatch", err)
					}
				}
			})
		}
	}
}

func TestMapHTMLWithOuterEncoder(t *testing.T) {
	w := httptest.NewRecorder()
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Set("Vary", "Accept-Encoding")
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	if err := writeMapHTML(w, r, []byte("outer encoder input")); err != nil {
		t.Fatal(err)
	}
	if w.Body.String() != "outer encoder input" || len(w.Header().Values("Vary")) != 1 {
		t.Fatal(w.Header(), w.Body)
	}
}
