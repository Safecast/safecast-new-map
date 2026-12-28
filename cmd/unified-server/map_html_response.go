package main

import (
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// A missing coding takes its wildcard weight. Identity remains available by
// default unless explicitly excluded by identity;q=0 or *;q=0.
func mapHTMLEncoding(fields []string) string {
	weights := map[string]float64{}
	for _, field := range fields {
		for _, item := range strings.Split(field, ",") {
			coding, params, err := mime.ParseMediaType(strings.TrimSpace(item))
			if err != nil {
				continue
			}
			q := 1.0
			if value, ok := params["q"]; ok {
				q, err = strconv.ParseFloat(value, 64)
				if err != nil || !(q >= 0 && q <= 1) {
					q = 0
				}
			}
			weights[coding] = q
		}
	}
	wildcard, hasWildcard := weights["*"]
	gz, ok := weights["gzip"]
	if !ok {
		gz = wildcard
	}
	identity, explicit := weights["identity"]
	if gz > 0 && (!explicit || gz >= identity) {
		return "gzip"
	}
	if (explicit && identity == 0) || (!explicit && hasWildcard && wildcard == 0) {
		return ""
	}
	return "identity"
}

var mapGzipWriters = sync.Pool{New: func() any {
	w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return w
}}

func variesByEncoding(fields []string) bool {
	for _, field := range fields {
		for _, value := range strings.Split(field, ",") {
			token := strings.TrimSpace(value)
			if token == "*" || strings.EqualFold(token, "Accept-Encoding") {
				return true
			}
		}
	}
	return false
}

// Called only after a successful template render. Error pages and API
// responses keep their existing handling.
func writeMapHTML(w http.ResponseWriter, r *http.Request, html []byte) error {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	if !variesByEncoding(h.Values("Vary")) {
		h.Add("Vary", "Accept-Encoding")
	}
	h.Del("Content-Length")
	encoding := h.Get("Content-Encoding")
	if encoding == "" {
		encoding = mapHTMLEncoding(r.Header.Values("Accept-Encoding"))
		switch encoding {
		case "":
			w.WriteHeader(http.StatusNotAcceptable)
			return nil
		case "identity":
			h.Set("Content-Length", strconv.Itoa(len(html)))
		case "gzip":
			h.Set("Content-Encoding", "gzip")
		}
	} else {
		// An outer encoder owns the representation and its length.
		encoding = "external"
	}
	if r.Method == http.MethodHead {
		return nil
	}
	if encoding != "gzip" {
		_, err := w.Write(html)
		return err
	}
	gz := mapGzipWriters.Get().(*gzip.Writer)
	gz.Reset(w)
	_, err := gz.Write(html)
	closeErr := gz.Close()
	gz.Reset(io.Discard)
	mapGzipWriters.Put(gz)
	if err != nil {
		return err
	}
	return closeErr
}
