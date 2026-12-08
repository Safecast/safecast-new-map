"""Safecast search / load dock panel."""

import webbrowser

from qgis.core import (
    Qgis,
    QgsApplication,
    QgsCoordinateReferenceSystem,
    QgsCoordinateTransform,
    QgsProject,
    QgsRectangle,
    QgsSettings,
)
from qgis.PyQt.QtCore import QDate, Qt
from qgis.PyQt.QtGui import QDoubleValidator
from qgis.PyQt.QtWidgets import (
    QAbstractItemView,
    QCheckBox,
    QComboBox,
    QDateEdit,
    QDockWidget,
    QFormLayout,
    QGroupBox,
    QHBoxLayout,
    QHeaderView,
    QLabel,
    QLineEdit,
    QPushButton,
    QSpinBox,
    QTableWidget,
    QTableWidgetItem,
    QVBoxLayout,
    QWidget,
)

from . import api
from .loader import FetchTask, build_layer
from .style import apply_dose_style

WGS84 = QgsCoordinateReferenceSystem("EPSG:4326")
SETTINGS_PREFIX = "safecast/"
TRACK_COLUMNS = ["Track", "Start", "Uploader", "Detector", "Points", "Max µSv/h"]
AIRBORNE_SPEED = 55.56  # m/s (200 km/h): the Safecast web map's airplane threshold


class SafecastDock(QDockWidget):
    def __init__(self, iface):
        super().__init__("Safecast")
        self.setObjectName("SafecastDock")
        self.iface = iface
        self.tasks = []
        self._track_rows = []
        self._build_ui()
        self._load_settings()

    # ---------------------------------------------------------------- UI
    def _build_ui(self):
        root = QWidget()
        lay = QVBoxLayout(root)

        # Server
        self.server = QLineEdit()
        self.server.setToolTip("Safecast map server (OGC API - Features at /ogc)")
        srv = QFormLayout()
        srv.addRow("Server", self.server)
        lay.addLayout(srv)

        # Area
        area_box = QGroupBox("Area")
        af = QFormLayout(area_box)
        self.area = QComboBox()
        self.area.addItems(["Current map extent", "Whole world"])
        af.addRow("Search in", self.area)
        place_row = QHBoxLayout()
        self.place = QLineEdit()
        self.place.setPlaceholderText("e.g. Fukushima, Kyiv, Chernobyl")
        self.place.returnPressed.connect(self._find_place)
        go = QPushButton("Zoom")
        go.clicked.connect(self._find_place)
        place_row.addWidget(self.place)
        place_row.addWidget(go)
        af.addRow("Place", place_row)
        lay.addWidget(area_box)

        # Filters
        flt_box = QGroupBox("Filters")
        ff = QFormLayout(flt_box)
        self.use_from, self.date_from = self._date_row(QDate.currentDate().addYears(-1))
        self.use_to, self.date_to = self._date_row(QDate.currentDate())
        ff.addRow("From", self._hbox(self.use_from, self.date_from))
        ff.addRow("To", self._hbox(self.use_to, self.date_to))
        self.user = QLineEdit()
        self.user.setPlaceholderText("uploader username (partial match)")
        ff.addRow("User", self.user)
        self.detector = QLineEdit()
        self.detector.setPlaceholderText("e.g. bGeigie, Radiacode")
        ff.addRow("Detector", self.detector)
        self.track_ids = QLineEdit()
        self.track_ids.setPlaceholderText("comma-separated track IDs")
        ff.addRow("Track IDs", self.track_ids)
        self.min_value, self.max_value = QLineEdit(), QLineEdit()
        for w, ph in ((self.min_value, "min"), (self.max_value, "max")):
            w.setValidator(QDoubleValidator(0.0, 1e6, 4))
            w.setPlaceholderText(ph)
        ff.addRow("µSv/h", self._hbox(self.min_value, QLabel("–"), self.max_value))
        self.no_airborne = QCheckBox("Exclude airplane data (≥ 200 km/h)")
        self.no_airborne.setToolTip(
            "Leaves out readings taken at flying speed and breaks track lines where they jump at "
            "flying speed. Untick to include flights."
        )
        ff.addRow("", self.no_airborne)
        self.max_features = QSpinBox()
        self.max_features.setRange(100, 1_000_000)
        self.max_features.setSingleStep(10_000)
        self.max_features.setToolTip("Stop downloading after this many features")
        ff.addRow("Max features", self.max_features)
        lay.addWidget(flt_box)

        # Actions
        b1 = QHBoxLayout()
        self.btn_search = QPushButton("Search tracks")
        self.btn_search.clicked.connect(self.search_tracks)
        self.btn_tracks_layer = QPushButton("Add as tracks layer")
        self.btn_tracks_layer.clicked.connect(self.add_tracks_layer)
        b1.addWidget(self.btn_search)
        b1.addWidget(self.btn_tracks_layer)
        lay.addLayout(b1)

        # Track results
        self.table = QTableWidget(0, len(TRACK_COLUMNS))
        self.table.setHorizontalHeaderLabels(TRACK_COLUMNS)
        self.table.setSelectionBehavior(QAbstractItemView.SelectionBehavior.SelectRows)
        self.table.setEditTriggers(QAbstractItemView.EditTrigger.NoEditTriggers)
        self.table.setSortingEnabled(True)
        self.table.horizontalHeader().setSectionResizeMode(QHeaderView.ResizeMode.ResizeToContents)
        self.table.doubleClicked.connect(lambda _: self.load_measurements())
        self.table.setToolTip("Select tracks, then Load measurements. Double-click loads directly.")
        lay.addWidget(self.table, 1)
        self.result_label = QLabel("")
        lay.addWidget(self.result_label)

        b2 = QHBoxLayout()
        self.btn_meas = QPushButton("Load measurements")
        self.btn_meas.setToolTip("Selected tracks if any, otherwise all filters above")
        self.btn_meas.clicked.connect(self.load_measurements)
        self.btn_open = QPushButton("Open on map")
        self.btn_open.clicked.connect(self._open_selected)
        b2.addWidget(self.btn_meas)
        b2.addWidget(self.btn_open)
        lay.addLayout(b2)

        self.btn_sensors = QPushButton("Add live sensors")
        self.btn_sensors.clicked.connect(self.add_sensors)
        lay.addWidget(self.btn_sensors)

        note = QLabel('Data: Safecast, <a href="https://creativecommons.org/publicdomain/zero/1.0/">CC0</a>')
        note.setOpenExternalLinks(True)
        lay.addWidget(note)
        self.setWidget(root)

    @staticmethod
    def _hbox(*widgets):
        h = QHBoxLayout()
        for w in widgets:
            h.addWidget(w)
        return h

    @staticmethod
    def _date_row(default):
        cb = QCheckBox()
        de = QDateEdit(default)
        de.setCalendarPopup(True)
        de.setDisplayFormat("yyyy-MM-dd")
        de.setEnabled(False)
        cb.toggled.connect(de.setEnabled)
        return cb, de

    # ---------------------------------------------------------- settings
    def _load_settings(self):
        s = QgsSettings()
        self.server.setText(s.value(SETTINGS_PREFIX + "server", api.DEFAULT_SERVER))
        self.max_features.setValue(int(s.value(SETTINGS_PREFIX + "max_features", 50_000)))
        self.no_airborne.setChecked(s.value(SETTINGS_PREFIX + "no_airborne", True, type=bool))

    def _save_settings(self):
        s = QgsSettings()
        s.setValue(SETTINGS_PREFIX + "server", self.server_url())
        s.setValue(SETTINGS_PREFIX + "max_features", self.max_features.value())
        s.setValue(SETTINGS_PREFIX + "no_airborne", self.no_airborne.isChecked())

    def server_url(self):
        return (self.server.text().strip() or api.DEFAULT_SERVER).rstrip("/")

    # ----------------------------------------------------------- filters
    def _bbox(self):
        if self.area.currentIndex() != 0:
            return None
        canvas = self.iface.mapCanvas()
        xform = QgsCoordinateTransform(canvas.mapSettings().destinationCrs(), WGS84, QgsProject.instance())
        try:
            r = xform.transformBoundingBox(canvas.extent())
        except Exception:  # noqa: BLE001 - projection edge cases → fall back to world
            return None
        r = r.intersect(QgsRectangle(-180, -90, 180, 90))
        if r.isEmpty():
            return None
        return f"{r.xMinimum():.6f},{r.yMinimum():.6f},{r.xMaximum():.6f},{r.yMaximum():.6f}"

    def _datetime(self):
        start = self.date_from.date().toString("yyyy-MM-dd") if self.use_from.isChecked() else ".."
        end = self.date_to.date().toString("yyyy-MM-dd") if self.use_to.isChecked() else ".."
        return None if start == end == ".." else f"{start}/{end}"

    def _filters(self, track_ids=None):
        ids = track_ids if track_ids is not None else self.track_ids.text().replace(" ", "")
        return {
            "bbox": self._bbox() if not ids else None,  # explicit tracks ignore the map extent
            "datetime": self._datetime(),
            "user": self.user.text().strip(),
            "detector": self.detector.text().strip(),
            "track_id": ids,
            "min_value": self.min_value.text().strip(),
            "max_value": self.max_value.text().strip(),
            "max_speed": AIRBORNE_SPEED if self.no_airborne.isChecked() else None,
        }

    def _describe(self, params):
        skip = ("bbox", "limit", "geometry", "max_speed")
        parts = [f"{k}={v}" for k, v in params.items() if v and k not in skip]
        if params.get("bbox"):
            parts.append("map extent")
        if not params.get("max_speed"):
            parts.append("incl. airplane")
        return ", ".join(parts) or "all"

    # ----------------------------------------------------------- actions
    def _run(self, description, collection, params, on_layer=None, max_features=None):
        self._save_settings()
        url = api.items_url(self.server_url(), collection, params)

        def done(task, ok):
            self.tasks.remove(task)
            if task.error:
                self._msg(f"{description}: {task.error}", Qgis.MessageLevel.Critical)
                return
            if not ok:
                return  # cancelled
            if on_layer:
                on_layer(task)
            if task.truncated:
                self._msg(
                    f"{description}: stopped at {len(task.features):,} features (Max features). "
                    "Narrow the filters or raise the limit.",
                    Qgis.MessageLevel.Warning,
                )

        task = FetchTask(description, url, max_features or self.max_features.value(), done)
        self.tasks.append(task)
        QgsApplication.taskManager().addTask(task)

    def _add_layer(self, collection, name, features, style_field, kind):
        if not features:
            self._msg(f"{name}: no features matched", Qgis.MessageLevel.Info)
            return
        layer = build_layer(collection, name, features)
        apply_dose_style(layer, style_field, kind)
        QgsProject.instance().addMapLayer(layer)
        self._msg(f"Added {name}: {len(features):,} features", Qgis.MessageLevel.Success)

    def search_tracks(self):
        params = dict(self._filters(), geometry="bbox", limit=500)
        self.result_label.setText("Searching…")
        self._run("Safecast track search", "tracks", params, self._fill_table, max_features=500)

    def _fill_table(self, task):
        self._track_rows = task.features
        self.table.setSortingEnabled(False)
        self.table.setRowCount(len(task.features))
        for row, f in enumerate(task.features):
            p = f.get("properties", {})
            values = [
                p.get("track_id"),
                (p.get("start_time") or "")[:10],
                p.get("uploader") or "",
                p.get("detector") or "",
                p.get("marker_count"),
                p.get("max_value"),
            ]
            for col, v in enumerate(values):
                item = QTableWidgetItem()
                if isinstance(v, (int, float)):
                    item.setData(Qt.ItemDataRole.DisplayRole, round(v, 3) if isinstance(v, float) else v)
                else:
                    item.setText(str(v or ""))
                self.table.setItem(row, col, item)
        self.table.setSortingEnabled(True)
        more = " (first 500 — narrow filters to see more)" if task.truncated else ""
        self.result_label.setText(f"{len(task.features)} tracks{more}")

    def _selected_track_ids(self):
        rows = sorted({i.row() for i in self.table.selectedIndexes()})
        return [self.table.item(r, 0).text() for r in rows if self.table.item(r, 0)]

    def add_tracks_layer(self):
        params = dict(self._filters(), limit=200)
        name = f"Safecast tracks ({self._describe(params)})"
        self._run(name, "tracks", params,
                  lambda t: self._add_layer("tracks", name, t.features, "max_value", "line"))

    def load_measurements(self):
        selected = self._selected_track_ids()
        params = dict(self._filters(",".join(selected) if selected else None), limit=5000)
        label = f"tracks {', '.join(selected[:3])}{'…' if len(selected) > 3 else ''}" if selected else self._describe(params)
        name = f"Safecast measurements ({label})"
        self._run(name, "measurements", params,
                  lambda t: self._add_layer("measurements", name, t.features, "value", "point"))

    def add_sensors(self):
        params = {"bbox": self._bbox(), "limit": 1000}
        name = "Safecast live sensors"
        self._run(name, "sensors", params,
                  lambda t: self._add_layer("sensors", name, t.features, "value", "point"))

    def _open_selected(self):
        for tid in self._selected_track_ids()[:5]:
            webbrowser.open(f"{self.server_url()}/trackid/{tid}")

    def _find_place(self):
        q = self.place.text().strip()
        if not q:
            return
        try:
            results = api.geocode(self.server_url(), q)
        except api.ApiError as e:
            self._msg(f"Place search failed: {e}", Qgis.MessageLevel.Warning)
            return
        if not results:
            self._msg(f"No place found for '{q}'", Qgis.MessageLevel.Info)
            return
        label, (w, s, e, n) = results[0]
        canvas = self.iface.mapCanvas()
        xform = QgsCoordinateTransform(WGS84, canvas.mapSettings().destinationCrs(), QgsProject.instance())
        canvas.setExtent(xform.transformBoundingBox(QgsRectangle(w, s, e, n)))
        canvas.refresh()
        self.area.setCurrentIndex(0)
        self._msg(f"Zoomed to {label}", Qgis.MessageLevel.Info)

    # ------------------------------------------------------------- misc
    def _msg(self, text, level):
        self.iface.messageBar().pushMessage("Safecast", text, level, 6)

    def cancel_tasks(self):
        for t in list(self.tasks):
            t.cancel()
