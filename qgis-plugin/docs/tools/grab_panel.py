#!/usr/bin/env python3
"""Capture the plugin dock as PNG, headless, in a QGIS theme. Usage (Flatpak QGIS 4):

  flatpak run --command=python3 --env=QT_QPA_PLATFORM=offscreen \\
    --env=PYTHONPATH=/app/share/qgis/python org.qgis.qgis//stable \\
    docs/tools/grab_panel.py default docs/tools/panel-light.png      # or "Night Mapping" ... panel-dark.png

The repo must be readable inside the sandbox (e.g. copy it under ~/.var/app/org.qgis.qgis/).
The track table is filled with a live search against simplemap.safecast.org.
"""
import sys, os, time
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".."))
from qgis.core import QgsApplication, QgsProject, QgsRectangle
QgsApplication.setPrefixPath("/app", True)
app = QgsApplication([], True); app.initQgis()
from qgis.gui import QgsMapCanvas, QgsMessageBar
from qgis.PyQt.QtCore import QDate, QCoreApplication
from qgis.PyQt.QtWidgets import QApplication
from safecast_simplemap import dock, loader, api

theme = sys.argv[1]  # default | Night Mapping
out = sys.argv[2]
print("themes", list(QgsApplication.uiThemes().keys()))
from qgis.PyQt.QtWidgets import QStyleFactory
app.setStyle(QStyleFactory.create("Fusion"))
if theme == "default":
    from qgis.PyQt.QtCore import Qt
    from qgis.PyQt.QtGui import QPalette, QColor
    try:
        app.styleHints().setColorScheme(Qt.ColorScheme.Light)
    except AttributeError:
        pass
    pal = QPalette()
    R = QPalette.ColorRole
    for role, col in [(R.Window, "#efefef"), (R.WindowText, "#1e1e1e"), (R.Base, "#ffffff"),
                      (R.AlternateBase, "#f5f5f5"), (R.Text, "#1e1e1e"), (R.Button, "#e8e8e8"),
                      (R.ButtonText, "#1e1e1e"), (R.Highlight, "#3584e4"), (R.HighlightedText, "#ffffff"),
                      (R.PlaceholderText, "#8a8a8a"), (R.Mid, "#c0c0c0"), (R.Dark, "#a0a0a0"),
                      (R.Light, "#ffffff"), (R.Midlight, "#f0f0f0"), (R.Shadow, "#707070"),
                      (R.ToolTipBase, "#ffffdc"), (R.ToolTipText, "#1e1e1e"), (R.Link, "#1a5fb4")]:
        pal.setColor(role, QColor(col))
    for role in (R.Text, R.WindowText, R.ButtonText):
        pal.setColor(QPalette.ColorGroup.Disabled, role, QColor("#a0a0a0"))
    pal.setColor(QPalette.ColorGroup.Disabled, R.Base, QColor("#f3f3f3"))
    app.setPalette(pal)
else:
    QgsApplication.setUITheme(theme)

class Iface:
    def __init__(self):
        self.canvas = QgsMapCanvas(); self.bar = QgsMessageBar()
    def mapCanvas(self): return self.canvas
    def messageBar(self): return self.bar

d = dock.SafecastDock(Iface())
d.server.setText("https://simplemap.safecast.org")
d.place.setText("Fukushima")
d.use_from.setChecked(True); d.date_from.setDate(QDate(2025, 1, 1))
d.user.setText("aizu")
d.resize(470, 820)
# fill the table with a real search
t = loader.FetchTask("t", api.items_url(d.server_url(), "tracks", {
    "bbox": "139.07,36.74,141.52,37.99", "datetime": "2025-01-01/..", "user": "aizu",
    "geometry": "bbox", "max_speed": 55.56, "limit": 500}), 500, lambda *a: None)
t.run(); d._fill_table(t)
d.table.selectRow(1)
d.show()
for _ in range(20):
    QApplication.processEvents(); time.sleep(0.05)
img = d.grab()
img.save(out)
print("saved", out, img.width(), img.height(), "rows", d.table.rowCount())
