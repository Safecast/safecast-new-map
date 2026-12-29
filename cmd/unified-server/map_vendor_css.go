package main

import (
	_ "embed"
	"html/template"
	"strings"
)

// Only build-time assets are trusted in this style block. Leaflet's images
// are relative to /static/leaflet.css, including on nested track pages.
var (
	//go:embed public_html/leaflet.css
	leafletCSS string
	//go:embed public_html/nouislider.min.css
	sliderCSS string
	//go:embed public_html/vendor/maplibre-gl-4.7.1.css
	mapLibreCSS string
)

var vendorCSS = template.CSS(strings.ReplaceAll(leafletCSS, "url(images/", "url(/static/images/") +
	"\n" + sliderCSS + "\n" + mapLibreCSS)

func mapVendorCSS() template.CSS { return vendorCSS }
