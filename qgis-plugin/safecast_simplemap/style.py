"""Safecast µSv/h colour scale (same stops as the web map's 'safecast' scheme)."""

from qgis.core import (
    QgsGraduatedSymbolRenderer,
    QgsLineSymbol,
    QgsMarkerSymbol,
    QgsRendererRange,
    QgsUnitTypes,
)
from qgis.PyQt.QtGui import QColor

STOPS = [
    (0.03, (0, 0, 139)),
    (0.05, (0, 71, 171)),
    (0.08, (65, 105, 225)),
    (0.12, (135, 206, 250)),
    (0.16, (0, 191, 255)),
    (0.23, (0, 255, 255)),
    (0.31, (64, 224, 208)),
    (0.43, (147, 112, 219)),
    (0.60, (186, 85, 211)),
    (0.87, (255, 0, 255)),
    (1.31, (255, 20, 147)),
    (2.13, (255, 0, 0)),
    (3.99, (255, 69, 0)),
    (10.09, (255, 165, 0)),
    (65.54, (255, 255, 0)),
]


def _symbol(kind, rgb):
    color = QColor(*rgb).name()
    if kind == "line":
        sym = QgsLineSymbol.createSimple({"color": color, "width": "0.8"})
    else:
        sym = QgsMarkerSymbol.createSimple(
            {"name": "circle", "color": color, "outline_style": "no", "size": "1.8"}
        )
        sym.setSizeUnit(QgsUnitTypes.RenderUnit.RenderMillimeters)
    return sym


def apply_dose_style(layer, field, kind="point"):
    """Graduated renderer on `field` (µSv/h) using the Safecast colour stops."""
    ranges = []
    lower = 0.0
    for upper, rgb in STOPS:
        ranges.append(QgsRendererRange(lower, upper, _symbol(kind, rgb), f"{lower:g} – {upper:g} µSv/h"))
        lower = upper
    ranges.append(QgsRendererRange(lower, 1e9, _symbol(kind, STOPS[-1][1]), f"> {lower:g} µSv/h"))
    layer.setRenderer(QgsGraduatedSymbolRenderer(field, ranges))
    layer.triggerRepaint()
