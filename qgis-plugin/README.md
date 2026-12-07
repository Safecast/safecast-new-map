# Safecast Simplemap – QGIS plugin

Search and load Safecast radiation data from simplemap.safecast.org as QGIS layers.

- **Search tracks** by area (map extent or place name), date range, uploader, detector, track ID and dose range. The results go into a table.
- **Load measurements** for the selected tracks, or for all filters, as a point layer.
- **Add as tracks layer**: one line per track, styled by the track's max dose.
- **Add live sensors**: latest reading of each fixed real-time sensor.

Layers use the Safecast µSv/h colour scale and have a date field ready for the Temporal Controller.

It uses the server's OGC API - Features endpoint (`/ogc`, collections `measurements`, `tracks`, `sensors`).
You can also add these collections in QGIS without the plugin: Layer → Add Layer → WFS / OGC API - Features → `https://simplemap.safecast.org/ogc`.

## Install (development)

    ./package.sh                      # builds dist/safecast_simplemap-<version>.zip

QGIS → Plugins → Manage and Install Plugins → Install from ZIP.

Supports QGIS 3.34+ and QGIS 4 (Qt6). Tested on QGIS 4.4.

## Notes

- The tracks list comes from the `track_statistics` materialized view, so tracks uploaded since its last refresh don't appear in track search yet. Their measurements still load through the measurements filters.
- Downloads run in the background (cancel them from the task bar) and stop at **Max features**.

## Source

Developed in [Safecast/safecast-new-map](https://github.com/Safecast/safecast-new-map) under `qgis-plugin/`, next to the
server endpoint it uses. It's mirrored to [Safecast/qgis-safecast-simplemap](https://github.com/Safecast/qgis-safecast-simplemap)
(also on [Codeberg](https://codeberg.org/Safecast/qgis-safecast-simplemap)) for releases and the QGIS plugin
repository. Sync both from the map repo with:

    git subtree push --prefix qgis-plugin qgis-plugin main
