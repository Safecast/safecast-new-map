"""Headless smoke test against the live server: panel UI, geocode, tracks/measurements/sensors
fetch + layer + style. Usage (Flatpak; lts = QGIS 3.28, stable = QGIS 4):

  flatpak run --command=python3 --env=QT_QPA_PLATFORM=offscreen \\
    --env=PYTHONPATH=/app/share/qgis/python \\
    --env=LD_PRELOAD=/usr/lib/x86_64-linux-gnu/libstdc++.so.6 \\
    org.qgis.qgis//lts tests/run_headless.py

(The plugin folder must be readable inside the sandbox, e.g. under ~/.var/app/org.qgis.qgis/.)
"""
import sys, os
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))
from qgis.core import QgsApplication, QgsProject, Qgis, QgsWkbTypes
app = QgsApplication([], True); app.initQgis()
from qgis.gui import QgsMapCanvas, QgsMessageBar
from qgis.PyQt.QtCore import QDate
print("QGIS", Qgis.QGIS_VERSION)
from safecast_simplemap import api, loader, style, dock, plugin  # noqa: import all modules

class Iface:
    def __init__(self):
        self.canvas = QgsMapCanvas(); self.bar = QgsMessageBar()
        self.canvas.setDestinationCrs(QgsProject.instance().crs())
    def mapCanvas(self): return self.canvas
    def messageBar(self): return self.bar
    def mainWindow(self): return None

S = os.environ.get("SAFECAST_SERVER", "https://simplemap.safecast.org")
ok = True
def check(name, cond, extra=""):
    global ok; ok &= bool(cond); print(("PASS " if cond else "FAIL ") + name, extra)

# Panel UI builds and filters produce the right params
iface = Iface()
d = dock.SafecastDock(iface)
d.server.setText(S); d.area.setCurrentIndex(1)
d.use_from.setChecked(True); d.date_from.setDate(QDate(2025, 1, 1))
f = d._filters()
check("dock builds + default airplane filter", f["max_speed"] == dock.AIRBORNE_SPEED and f["datetime"] == "2025-01-01/..", str(f))

# geocode
g = api.geocode(S, "Fukushima")
check("geocode", g and "福島県" in g[0][0], g[0][0] if g else "")

def fetch(coll, params, maxf):
    t = loader.FetchTask("t", api.items_url(S, coll, params), maxf, lambda *a: None)
    return t.run(), t

for coll, params, field, kind, maxf in [
    ("tracks", {"bbox": "139,36.7,141.6,38", "datetime": "2025-01-01/..", "max_speed": 55.56, "limit": 50}, "max_value", "line", 50),
    ("measurements", {"track_id": "Z4Frmp", "max_speed": 55.56, "limit": 5000}, "value", "point", 20000),
    ("sensors", {"limit": 1000}, "value", "point", 2000),
]:
    res, t = fetch(coll, params, maxf)
    lyr = loader.build_layer(coll, coll, t.features)
    style.apply_dose_style(lyr, field, kind)
    QgsProject.instance().addMapLayer(lyr)
    f0 = next(lyr.getFeatures())
    dt_field = loader.SCHEMAS[coll][1]
    check(f"{coll}: fetch+layer+style",
          res and lyr.isValid() and lyr.featureCount() == len(t.features) > 0 and lyr.renderer().type() == "graduatedSymbol"
          and f0[dt_field] is not None and f0.hasGeometry(),
          f"{lyr.featureCount()} {QgsWkbTypes.displayString(lyr.wkbType())} {f0[dt_field]}")

# plugin entry point loads
p = plugin.SafecastPlugin(iface)
check("plugin class", hasattr(p, "initGui") and hasattr(p, "unload"))
print("ALL PASS" if ok else "SOME FAILED")
app.exitQgis()
