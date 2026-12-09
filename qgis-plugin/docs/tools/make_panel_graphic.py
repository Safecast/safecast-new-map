#!/usr/bin/env python3
"""Build the annotated panel graphics (docs/panel-light.svg, docs/panel-dark.svg).

Inputs are real captures of the plugin dock made with grab_panel.py:
  panel-light.png (QGIS default theme), panel-dark.png (QGIS "Night Mapping").
Marker positions are in screenshot pixels and differ per theme (different widget metrics).
"""

import base64
import os
import textwrap
from xml.sax.saxutils import escape

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "..")

# Safecast µSv/h colour stops (same as the web map and style.py)
STOPS = [(0.03, "#00008b"), (0.05, "#0047ab"), (0.08, "#4169e1"), (0.12, "#87cefa"),
         (0.16, "#00bfff"), (0.23, "#00ffff"), (0.31, "#40e0d0"), (0.43, "#9370db"),
         (0.60, "#ba55d3"), (0.87, "#ff00ff"), (1.31, "#ff1493"), (2.13, "#ff0000"),
         (3.99, "#ff4500"), (10.09, "#ffa500"), (65.54, "#ffff00")]

GROUPS = [
    ("Connection", [
        (1, "Server", "Safecast map server. Default https://simplemap.safecast.org, remembered between sessions."),
    ]),
    ("Area", [
        (2, "Search in", "Current map extent (only what is visible on the map) or Whole world."),
        (3, "Place + Zoom", "Type a place name and press Zoom or Enter to jump there; the search area follows the map."),
    ]),
    ("Filters (all optional)", [
        (4, "From / To", "Tick a box to filter by date. Tracks match when they overlap the range."),
        (5, "User", "Uploader username, partial match (e.g. “aizu”)."),
        (6, "Detector", "Detector name, partial match (e.g. bGeigie, Radiacode)."),
        (7, "Track IDs", "Comma-separated IDs (from simplemap …/trackid/<ID>). Overrides the area."),
        (8, "µSv/h min – max", "Dose-rate range; for tracks it applies to their highest reading."),
        (9, "Exclude airplane data", "On by default: drops readings ≥ 200 km/h and breaks lines at flying-speed jumps."),
        (10, "Max features", "Downloads stop after this many features (default 50,000)."),
    ]),
    ("Results & actions", [
        (11, "Search tracks", "Lists matching tracks (up to 500) in the table below."),
        (12, "Add as tracks layer", "Adds one line per track, coloured by its highest dose rate."),
        (13, "Track table", "Sortable by column. Ctrl/Shift-click to select several; double-click loads a track."),
        (14, "Result count", "Number of tracks found for the current filters."),
        (15, "Load measurements", "Point layer of the selected tracks — or of all filters when none are selected."),
        (16, "Open on map", "Opens the selected tracks on simplemap.safecast.org in your browser."),
        (17, "Add live sensors", "Latest reading of each fixed real-time sensor in the area."),
    ]),
]

# Marker centre (x, y) in screenshot pixels for each number.
MARKERS = {
    "light": {1: (446, 19), 2: (412, 76), 3: (342, 104), 4: (200, 174), 5: (432, 231), 6: (432, 259),
              7: (432, 287), 8: (432, 315), 9: (362, 342), 10: (412, 369), 11: (212, 409),
              12: (440, 409), 13: (-18, 600), 14: (112, 727), 15: (212, 751), 16: (440, 751),
              17: (440, 779)},
    "dark": {1: (446, 19), 2: (412, 72), 3: (384, 100), 4: (200, 165), 5: (432, 225), 6: (432, 253),
             7: (432, 281), 8: (432, 309), 9: (372, 333), 10: (412, 359), 11: (212, 398),
             12: (440, 398), 13: (-18, 590), 14: (112, 723), 15: (212, 749), 16: (440, 749),
             17: (440, 777)},
}

THEMES = {
    "light": dict(bg="#ffffff", text="#1f2328", muted="#59636e", border="#d0d7de", bar="#e1e4e8",
                  bar_text="#1f2328", heading="#0969da", marker="#d9480f", marker_text="#ffffff",
                  shadow="#1f2328", shadow_op="0.18"),
    "dark": dict(bg="#0d1117", text="#e6edf3", muted="#9198a1", border="#30363d", bar="#2b2b2b",
                 bar_text="#e6edf3", heading="#4493f8", marker="#ff7b39", marker_text="#0d1117",
                 shadow="#000000", shadow_op="0.6"),
}

W = 1400
PX, PY = 40, 128           # panel image position
PW, PH = 470, 820          # panel image size
LX = PX + PW + 56          # legend x
FONT = "Inter, 'Segoe UI', Roboto, Helvetica, Arial, sans-serif"


def build(theme):
    c = THEMES[theme]
    png = os.path.join(HERE, f"panel-{theme}.png")
    with open(png, "rb") as fh:
        b64 = base64.b64encode(fh.read()).decode()
    o = []
    a = o.append
    a(f'<title>Safecast Simplemap QGIS plugin panel ({theme} mode)</title>')
    a(f'<defs><filter id="sh" x="-10%" y="-10%" width="120%" height="120%">'
      f'<feDropShadow dx="0" dy="6" stdDeviation="10" flood-color="{c["shadow"]}" '
      f'flood-opacity="{c["shadow_op"]}"/></filter>'
      f'<clipPath id="clip"><rect x="{PX}" y="{PY - 28}" width="{PW}" height="{PH + 28}" rx="8"/></clipPath></defs>')
    a('__BG__')

    # Title
    a(f'<text x="{PX}" y="44" font-size="24" font-weight="700" fill="{c["text"]}">'
      f'Safecast Simplemap — QGIS panel</text>')
    a(f'<text x="{PX}" y="70" font-size="14" fill="{c["muted"]}">'
      f'Open it with the Safecast toolbar button or Web → Safecast → Safecast data. Captured from the real plugin in QGIS 4.</text>')

    # Panel with a dock title bar
    a(f'<g filter="url(#sh)"><rect x="{PX}" y="{PY - 28}" width="{PW}" height="{PH + 28}" rx="8" '
      f'fill="{c["bar"]}"/></g>')
    a(f'<g clip-path="url(#clip)">')
    a(f'<rect x="{PX}" y="{PY - 28}" width="{PW}" height="28" fill="{c["bar"]}"/>')
    a(f'<text x="{PX + 12}" y="{PY - 9}" font-size="13" font-weight="600" fill="{c["bar_text"]}">Safecast</text>')
    a(f'<text x="{PX + PW - 40}" y="{PY - 9}" font-size="13" fill="{c["muted"]}">❐  ✕</text>')
    a(f'<image x="{PX}" y="{PY}" width="{PW}" height="{PH}" href="data:image/png;base64,{b64}"/>')
    a('</g>')
    a(f'<rect x="{PX}" y="{PY - 28}" width="{PW}" height="{PH + 28}" rx="8" fill="none" '
      f'stroke="{c["border"]}"/>')

    # Markers on the panel
    for n, (mx, my) in MARKERS[theme].items():
        x, y = PX + mx, PY + my
        if mx < 0:  # marker outside the panel: leader line to the widget
            a(f'<line x1="{x + 11}" y1="{y}" x2="{PX + 14}" y2="{y}" stroke="{c["marker"]}" stroke-width="2"/>')
        a(f'<circle cx="{x}" cy="{y}" r="11" fill="{c["marker"]}" stroke="{c["bg"]}" stroke-width="2"/>')
        a(f'<text x="{x}" y="{y + 4.5}" text-anchor="middle" font-size="12" font-weight="700" '
          f'fill="{c["marker_text"]}">{n}</text>')

    # Legend
    y = PY - 14
    for heading, items in GROUPS:
        a(f'<text x="{LX}" y="{y}" font-size="13" font-weight="700" letter-spacing="0.6" '
          f'fill="{c["heading"]}">{escape(heading.upper())}</text>')
        y += 22
        for n, name, desc in items:
            a(f'<circle cx="{LX + 11}" cy="{y + 2}" r="11" fill="{c["marker"]}"/>')
            a(f'<text x="{LX + 11}" y="{y + 6.5}" text-anchor="middle" font-size="12" font-weight="700" '
              f'fill="{c["marker_text"]}">{n}</text>')
            a(f'<text x="{LX + 32}" y="{y + 7}" font-size="14.5" font-weight="600" fill="{c["text"]}">'
              f'{escape(name)}</text>')
            lines = textwrap.wrap(desc, 104)
            for i, line in enumerate(lines):
                a(f'<text x="{LX + 32}" y="{y + 25 + i * 17}" font-size="13.5" fill="{c["muted"]}">'
                  f'{escape(line)}</text>')
            y += 26 + 17 * len(lines)
        y += 8

    # Colour scale
    y += 4
    a(f'<text x="{LX}" y="{y}" font-size="13" font-weight="700" letter-spacing="0.6" '
      f'fill="{c["heading"]}">LAYER COLOURS (µSv/h)</text>')
    y += 12
    sw = (W - 40 - LX) / len(STOPS)
    for i, (v, col) in enumerate(STOPS):
        a(f'<rect x="{LX + i * sw:.1f}" y="{y}" width="{sw + 0.5:.1f}" height="16" fill="{col}"/>')
    a(f'<rect x="{LX}" y="{y}" width="{W - 40 - LX}" height="16" fill="none" stroke="{c["border"]}"/>')
    for i in (0, 4, 8, 11, 14):
        v = STOPS[i][0]
        a(f'<text x="{LX + i * sw + sw / 2:.1f}" y="{y + 32}" text-anchor="middle" font-size="12" '
          f'fill="{c["muted"]}">{v:g}</text>')
    a('</svg>')
    H = int(max(PY + PH, y + 32) + 32)
    head = (f'<svg xmlns="http://www.w3.org/2000/svg" width="{W}" height="{H}" viewBox="0 0 {W} {H}" '
            f'font-family="{escape(FONT)}">')
    o = [head] + [f'<rect width="{W}" height="{H}" fill="{c["bg"]}"/>' if x == "__BG__" else x for x in o]

    path = os.path.join(OUT, f"panel-{theme}.svg")
    with open(path, "w", encoding="utf-8") as fh:
        fh.write("\n".join(o))
    return path, H


for t in ("light", "dark"):
    p, bottom = build(t)
    print(p, "height", bottom)
