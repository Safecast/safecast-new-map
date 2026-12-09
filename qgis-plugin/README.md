# Safecast Simplemap – QGIS plugin

Search and load [Safecast](https://safecast.org) radiation data from
[simplemap.safecast.org](https://simplemap.safecast.org) straight into QGIS.

Safecast volunteers have recorded well over 100 million radiation measurements worldwide with
bGeigie and other mobile detectors since 2011, and run a network of fixed real-time sensors.
With this plugin you can find that data by place, date, uploader, detector or dose level, and
load it as ordinary QGIS layers to style, analyse, combine with your own data, and export.

All Safecast data is released under [CC0](https://creativecommons.org/publicdomain/zero/1.0/) (public domain).

## Features

- **Search tracks:** find measurement drives (tracks) in the current map view or near a named
  place, filtered by date range, uploader, detector, track ID and dose rate. Results are listed
  in a sortable table.
- **Load measurements:** load every individual reading of the selected tracks, or of your
  filters, as a point layer.
- **Tracks layer:** one line per track, coloured by its highest dose rate.
- **Live sensors:** the latest reading of each fixed real-time sensor (Pointcast, Solarcast,
  bGeigieZen, nGeigie, …).
- **Safecast colour scale:** layers use the same µSv/h colours as the Safecast web map, with a
  legend.
- **Time-aware:** each layer has a date field set up for the QGIS Temporal Controller, so you
  can animate drives over time.
- **Clean tracks:** airplane data is excluded by default (you can switch it back on); GPS glitches and recording gaps don't produce straight lines across the map.
- **Background downloads:** you can keep working while data loads, cancel from the task bar,
  and a feature cap stops very large requests.

## Requirements

- QGIS 3.28 or newer, including QGIS 4 (Qt6). Tested on QGIS 3.28 (Qt5) and 4.4 (Qt6).
- An internet connection. No account or API key is needed.

## Installation

**From the QGIS plugin repository (recommended):**

1. In QGIS, open **Plugins → Manage and Install Plugins…**.
2. While the plugin is marked *experimental*, enable **Settings → Show also experimental plugins**.
3. Search for **Safecast Simplemap** and click **Install Plugin**.

**From a ZIP file:**

1. Download the zip from the plugin's page on [plugins.qgis.org](https://plugins.qgis.org), or build
   it from this repository with `./package.sh` (it is written to `dist/`).
2. In QGIS, open **Plugins → Manage and Install Plugins… → Install from ZIP** and select the file.

After installing, open the panel with the Safecast toolbar button (yellow and black trefoil) or
**Web → Safecast → Safecast data**.

## Using the plugin

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/panel-dark.svg">
  <img alt="The Safecast panel in QGIS with numbered callouts for every field and button" src="docs/panel-light.svg">
</picture>

The numbers in the picture match the sections below. Regenerate it with `docs/tools/grab_panel.py`
(captures the real panel in QGIS) and `docs/tools/make_panel_graphic.py` (adds the callouts).

### 1. Pick an area

| Option | What it does |
|---|---|
| **Search in → Current map extent** | Searches only what is visible in the map canvas. Zoom or pan first. |
| **Search in → Whole world** | No area limit. Combine it with other filters, otherwise results can be very large. |
| **Place** | Type a place name (e.g. *Fukushima*, *Kyiv*, *Chernobyl*) and press **Zoom**. The map zooms there and the area switches to *Current map extent*. |

Tip: add a basemap first (e.g. OpenStreetMap from the Browser panel → XYZ Tiles) so you can see
where you are.

### 2. Set filters (all optional)

| Filter | Meaning |
|---|---|
| **From / To** | Tick the box to use a date. Tracks match if they overlap the range; measurements match if they were recorded within it. |
| **User** | Uploader's username, partial match, not case-sensitive (e.g. `aizu`). |
| **Detector** | Detector name, partial match (e.g. `bGeigie`, `Radiacode`, `bGeigie-2022`). |
| **Track IDs** | One or more track IDs, comma-separated (the ID in a simplemap URL `…/trackid/<ID>`). When set, the area filter is ignored. |
| **µSv/h min / max** | Dose-rate range. For tracks this applies to the track's highest reading; for measurements, to each reading. |
| **Exclude airplane data** | On by default. Leaves out readings taken at ≥ 200 km/h and breaks track lines where they jump at flying speed, so flights don't show up as long straight lines. Untick to include airborne measurements. |
| **Max features** | Download stops after this many features (default 50,000). Raise it for big exports. |

### 3. Find and load data

- **Search tracks** fills the table with matching tracks (up to 500): ID, start date, uploader,
  detector, number of points and maximum µSv/h. Click a column header to sort.
- **Load measurements:**
  - With tracks selected in the table (Ctrl/Shift-click for several), it loads the readings of those tracks.
  - With nothing selected, it loads all readings matching the filters and area.
  - Double-clicking a track loads it directly.
- **Add as tracks layer** adds the matching tracks as lines coloured by max dose. This is good
  for an overview of where and when people have measured.
- **Open on map** opens the selected tracks on simplemap.safecast.org in your browser.
- **Add live sensors** adds the current reading of each fixed sensor in the chosen area.

Each load becomes a new layer named after its filters, e.g.
`Safecast measurements (tracks ALx884)`. Layers are temporary (in memory). To keep one,
right-click it → **Export → Save Features As…** (GeoPackage, Shapefile, CSV, KML, …), or save
the project.

### Example: drives around Fukushima since 2024

1. Type `Fukushima` in **Place** → **Zoom**.
2. Tick **From** and set `2024-01-01`.
3. Click **Search tracks**, then sort by **Max µSv/h**.
4. Select the interesting tracks → **Load measurements**.
5. Open **View → Panels → Temporal Controller**, enable the layer's temporal setting
   (Layer Properties → Temporal) and press play to replay the drives.

## Layer fields

**Measurements** (points)

| Field | Description |
|---|---|
| `id` | Measurement ID |
| `value` | Dose rate in µSv/h |
| `cpm` | Counts per minute (raw detector count) |
| `captured_at` | Date and time of the reading |
| `track_id` | Track the reading belongs to |
| `detector`, `device_id` | Detector name and device |
| `altitude`, `speed` | Altitude (m) and speed at the time of the reading |
| `has_spectrum` | Whether a gamma spectrum is stored for this point (view it on simplemap) |
| `uploader` | Uploader's username |

**Tracks** (lines): `track_id`, `uploader`, `filename`, `detector`, `start_time`, `end_time`,
`marker_count`, `spectra_count`, `avg_value`, `max_value` (µSv/h), `url` (link to the track on simplemap).

**Live sensors** (points): `device_id`, `device_name`, `type`, `value`, `unit`, `last_reading_at`.

## Colour scale

The same stops as the Safecast map, from dark blue (≤ 0.03 µSv/h) through cyan, purple, magenta
and red to yellow (> 65 µSv/h). Typical natural background is roughly 0.05–0.2 µSv/h. To use a
different style, change the symbology as you would for any QGIS layer.

## Without the plugin

The data comes from Safecast's standard **OGC API - Features** service, so any GIS client can use it:

- QGIS: **Layer → Add Layer → Add WFS / OGC API - Features Layer**, URL `https://simplemap.safecast.org/ogc`
- Collections: `measurements`, `tracks`, `sensors`
- Extra query parameters: `datetime`, `track_id`, `user`, `detector`, `min_value`, `max_value`

Example: `https://simplemap.safecast.org/ogc/collections/tracks/items?bbox=140,37,141.5,38&datetime=2024-01-01/..`

## Troubleshooting

| Problem | Solution |
|---|---|
| "no features matched" | Check the map extent (zoom out or pick *Whole world*), clear filters, or widen the dates. |
| A recent upload is missing from **Search tracks** | The track list is refreshed periodically, so very new uploads can take a while to appear. Their measurements can still be loaded with the filters. |
| Download stops with "stopped at N features" | The **Max features** limit was reached. Narrow the filters or raise the limit. |
| Loading is slow | Large areas with many drives (e.g. all of Fukushima prefecture) contain millions of points. Use dates, a user or selected tracks to narrow the request. |
| Network errors | Check your connection and that `Server` in the panel is `https://simplemap.safecast.org`. Proxy settings come from QGIS (Settings → Options → Network). |

## Feedback and contributing

- Issues and ideas: [GitHub issues](https://github.com/Safecast/qgis-safecast-simplemap/issues)
- Questions about Safecast data: [safecast.org](https://safecast.org)

### Source

Developed in [Safecast/safecast-new-map](https://github.com/Safecast/safecast-new-map) under
`qgis-plugin/`, next to the server endpoint it uses. It's mirrored to
[Safecast/qgis-safecast-simplemap](https://github.com/Safecast/qgis-safecast-simplemap) (also on
[Codeberg](https://codeberg.org/Safecast/qgis-safecast-simplemap)) for releases and the QGIS plugin
repository. Sync both from the map repo with:

    git subtree push --prefix qgis-plugin qgis-plugin main

Smoke test on QGIS 3 and 4 (headless, against the live server): see `tests/run_headless.py`.

To build a release zip (with LICENSE included, as the QGIS repository requires): `./package.sh`.

## License

Plugin code: MIT (see `LICENSE`). Safecast data: CC0.
