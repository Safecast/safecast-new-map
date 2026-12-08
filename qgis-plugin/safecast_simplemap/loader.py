"""Background paging download and conversion to memory layers."""

import json

from qgis.core import (
    QgsFeature,
    QgsFeedback,
    QgsFields,
    QgsJsonUtils,
    QgsTask,
    QgsVectorLayer,
)
from qgis.PyQt.QtCore import QDateTime, Qt

from . import api

# (memory-layer field spec, datetime fields, temporal field) per collection.
SCHEMAS = {
    "measurements": (
        [
            ("id", "long"), ("value", "double"), ("unit", "string"), ("cpm", "double"),
            ("captured_at", "datetime"), ("track_id", "string"), ("detector", "string"),
            ("device_id", "string"), ("altitude", "double"), ("speed", "double"),
            ("has_spectrum", "boolean"), ("uploader", "string"),
        ],
        "captured_at",
    ),
    "tracks": (
        [
            ("track_id", "string"), ("uploader", "string"), ("filename", "string"),
            ("detector", "string"), ("start_time", "datetime"), ("end_time", "datetime"),
            ("marker_count", "long"), ("spectra_count", "long"), ("avg_value", "double"),
            ("max_value", "double"), ("unit", "string"), ("url", "string"),
        ],
        "start_time",
    ),
    "sensors": (
        [
            ("device_id", "string"), ("device_name", "string"), ("type", "string"),
            ("value", "double"), ("unit", "string"), ("last_reading_at", "datetime"),
        ],
        "last_reading_at",
    ),
}


class FetchTask(QgsTask):
    """Follows OGC `next` links until exhausted, cancelled or max_features reached."""

    def __init__(self, description, url, max_features, on_done):
        super().__init__(description, QgsTask.Flag.CanCancel)
        self.url = url
        self.max_features = max_features
        self.on_done = on_done
        self.features = []
        self.truncated = False
        self.error = None
        self._feedback = QgsFeedback()

    def cancel(self):
        self._feedback.cancel()
        super().cancel()

    def run(self):
        url = self.url
        try:
            while url and not self.isCanceled():
                page = api.get_json(url, self._feedback)
                self.features.extend(page.get("features", []))
                total = page.get("numberMatched")
                goal = min(total, self.max_features) if total else self.max_features
                self.setProgress(min(100.0, 100.0 * len(self.features) / max(goal, 1)))
                url = api.next_link(page)
                if len(self.features) >= self.max_features:
                    self.truncated = bool(url) or len(self.features) > self.max_features
                    self.features = self.features[: self.max_features]
                    break
        except api.ApiError as e:
            self.error = str(e)
            return False
        return not self.isCanceled()

    def finished(self, result):
        self.on_done(self, result)


def _to_value(kind, v):
    if v is None:
        return None
    if kind == "datetime":
        dt = QDateTime.fromString(str(v), Qt.DateFormat.ISODate)
        return dt if dt.isValid() else None
    return v


def build_layer(collection, name, features):
    """Create a memory layer (EPSG:4326) from GeoJSON feature dicts."""
    fields_spec, temporal_field = SCHEMAS[collection]
    types = {f["geometry"]["type"] for f in features if f.get("geometry")}
    geom_type = next(iter(types), "Point")
    multi = any(t.startswith("Multi") for t in types)
    if multi and not geom_type.startswith("Multi"):
        geom_type = "Multi" + geom_type
    uri = f"{geom_type}?crs=EPSG:4326&" + "&".join(f"field={n}:{t}" for n, t in fields_spec)
    layer = QgsVectorLayer(uri, name, "memory")

    # Parse geometries in one go; attributes are filled in explicitly with types.
    fc = json.dumps({"type": "FeatureCollection", "features": features})
    parsed = QgsJsonUtils.stringToFeatureList(fc, QgsFields())
    out = []
    lfields = layer.fields()
    for src, pf in zip(features, parsed):
        props = src.get("properties") or {}
        feat = QgsFeature(lfields)
        if collection == "measurements":
            props = dict(props, id=src.get("id"))
        feat.setAttributes([_to_value(t, props.get(n)) for n, t in fields_spec])
        if pf.hasGeometry():
            geom = pf.geometry()
            if multi:
                geom.convertToMultiType()
            feat.setGeometry(geom)
        out.append(feat)
    layer.dataProvider().addFeatures(out)
    layer.updateExtents()
    _enable_temporal(layer, temporal_field)
    return layer


def _enable_temporal(layer, field):
    """Let the QGIS temporal controller animate the layer by date."""
    tp = layer.temporalProperties()
    try:
        from qgis.core import Qgis

        mode = Qgis.VectorTemporalMode.FeatureDateTimeInstantFromField
    except (ImportError, AttributeError):
        from qgis.core import QgsVectorLayerTemporalProperties

        mode = QgsVectorLayerTemporalProperties.ModeFeatureDateTimeInstantFromField
    tp.setMode(mode)
    tp.setStartField(field)
    tp.setIsActive(False)  # opt-in: user enables it in layer properties / time controller
