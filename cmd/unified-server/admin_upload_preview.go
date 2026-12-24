package main

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"safecast-new-map/pkg/database"
)

const previewMaxPoints = 6000

// adminPreviewUploadHandler shows a held upload on a map, straight from the
// archived original (nothing is stored in the markers table).
// GET /api/admin/uploads/preview?id=<uploadID>
func adminPreviewUploadHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	authorized, password := checkAdminAuth(w, r)
	if !authorized {
		return
	}
	if db == nil || db.DB == nil {
		http.Error(w, "database not available", http.StatusServiceUnavailable)
		return
	}
	id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	if err != nil {
		http.Error(w, "need id", http.StatusBadRequest)
		return
	}
	u, err := db.GetHeldUpload(r.Context(), id)
	if err != nil {
		http.Error(w, "upload not found", http.StatusNotFound)
		return
	}
	content := loadUploadContent(r.Context(), u.ID, u.TrackID, u.Filename)
	if len(content) == 0 && u.Status != database.UploadHeld {
		back := "/api/admin/uploads"
		if password != "" {
			back += "?password=" + url.QueryEscape(password)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<p style="font-family:sans-serif">This upload was already <b>%s</b>, so there is nothing left to preview. `+
			`<a href="%s">Back to uploads</a></p>`, html.EscapeString(u.Status), html.EscapeString(back))
		return
	}
	if len(content) == 0 {
		http.Error(w, "held file not found (not stored in database or archive)", http.StatusFailedDependency)
		return
	}
	markers, stats, _, _, err := parseBGeigieLines(strings.NewReader(string(content)), u.TrackID)
	if err != nil {
		http.Error(w, "parse failed: "+err.Error(), http.StatusUnprocessableEntity)
		return
	}

	type pt struct {
		Lat  float64 `json:"a"`
		Lon  float64 `json:"o"`
		Dose float64 `json:"d"`
		T    string  `json:"t"`
	}
	step := 1
	if len(markers) > previewMaxPoints {
		step = (len(markers) + previewMaxPoints - 1) / previewMaxPoints
	}
	pts := make([]pt, 0, len(markers)/step+1)
	for i := 0; i < len(markers); i += step {
		m := markers[i]
		pts = append(pts, pt{m.Lat, m.Lon, m.DoseRate, time.Unix(m.Date, 0).UTC().Format("2006-01-02 15:04:05")})
	}
	data, _ := json.Marshal(pts)

	reasons := describeHoldReasons(strings.Split(u.HoldReasons, ","))
	if u.HoldReasons == "" {
		reasons = "-"
	}
	pw := ""
	if password != "" {
		pw = "&password=" + url.QueryEscape(password)
	}
	actions := ""
	if u.Status == database.UploadHeld {
		actions = `<button onclick="act('approve')" style="background:#2e7d32">Approve</button> <button onclick="act('reject')" style="background:#b71c1c">Reject</button>`
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, previewPage,
		html.EscapeString(u.Filename), html.EscapeString(u.Filename), u.Status,
		len(markers), stats.DataLines, stats.GPSInvalid, stats.NoLocation, stats.BadLines, actions, html.EscapeString(reasons),
		data, u.ID, pw)
}

const previewPage = `<!DOCTYPE html><html><head><meta charset="utf-8"><title>Preview: %s</title>
<link rel="stylesheet" href="/static/leaflet.css">
<style>body{margin:0;font-family:sans-serif}#bar{padding:8px 12px;background:#222;color:#fff;font-size:14px}
#bar button{color:#fff;border:0;border-radius:3px;padding:5px 12px;cursor:pointer;margin-left:6px}
#why{padding:6px 12px;background:#fff3cd;color:#5c4400;font-size:14px;border-bottom:1px solid #e0a800}
#map{position:absolute;top:92px;bottom:0;left:0;right:0}
#legend{position:absolute;z-index:1000;bottom:20px;left:10px;background:#fff;padding:6px 10px;border-radius:4px;font-size:12px}
i.c{display:inline-block;width:10px;height:10px;border-radius:50%%;margin-right:4px}</style></head><body>
<div id="bar"><b>%s</b> &mdash; status: %s &nbsp;|&nbsp; %d points (%d data lines, GPS invalid %d, no location %d, unreadable %d) <span style="float:right">%s</span></div>
<div id="why"><b>Why on hold:</b> %s</div>
<div id="map"></div>
<div id="legend"></div>
<script src="/static/leaflet.js"></script>
<script>
const pts=%s, id=%d, pw=%q;
const map=L.map('map');
L.tileLayer('https://{s}.tile.openstreetmap.org/{z}/{x}/{y}.png',{maxZoom:19,attribution:'&copy; OpenStreetMap'}).addTo(map);
const S=[[0.03,0,0,139],[0.05,0,71,171],[0.08,65,105,225],[0.12,135,206,250],[0.16,0,191,255],[0.23,0,255,255],[0.31,64,224,208],[0.43,147,112,219],[0.60,186,85,211],[0.87,255,0,255],[1.31,255,20,147],[2.13,255,0,0],[3.99,255,69,0],[10.09,255,165,0],[65.54,255,255,0]];
const col=d=>{if(d<=S[0][0])return 'rgb('+S[0].slice(1)+')';for(let i=1;i<S.length;i++){if(d<=S[i][0]){const a=S[i-1],b=S[i],f=(d-a[0])/(b[0]-a[0]);return 'rgb('+[1,2,3].map(k=>Math.round(a[k]+(b[k]-a[k])*f)).join(',')+')'}}return 'rgb('+S[S.length-1].slice(1)+')'};
document.getElementById('legend').innerHTML='<b>&micro;Sv/h</b><br>'+S.map(x=>'<i class="c" style="background:rgb('+x.slice(1)+')"></i>'+x[0]).join(' ');
const g=L.featureGroup();
if(pts.length>1)L.polyline(pts.map(p=>[p.a,p.o]),{color:'#888',weight:1,opacity:.5}).addTo(g);
pts.forEach(p=>L.circleMarker([p.a,p.o],{radius:4,color:col(p.d),fillColor:col(p.d),fillOpacity:.8,weight:1}).bindPopup(p.d.toFixed(3)+' &micro;Sv/h<br>'+p.t).addTo(g));
g.addTo(map);
if(pts.length)map.fitBounds(g.getBounds().pad(.1));else map.setView([0,0],2);
async function act(a){if(!confirm((a==='approve'?'Approve and import':'Reject')+' this upload?'))return;
const r=await fetch('/api/admin/uploads/review?id='+id+'&action='+a+pw,{method:'POST'});
if(!r.ok){alert('Failed: '+await r.text());return}location.href='/api/admin/uploads?status=held'+pw}
</script></body></html>`
