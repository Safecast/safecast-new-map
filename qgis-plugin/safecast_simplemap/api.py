"""Thin client for the Safecast OGC API - Features endpoint."""

import json
from urllib.parse import urlencode

from qgis.core import QgsBlockingNetworkRequest
from qgis.PyQt.QtCore import QUrl
from qgis.PyQt.QtNetwork import QNetworkRequest

DEFAULT_SERVER = "https://simplemap.safecast.org"


class ApiError(Exception):
    pass


def items_url(server, collection, params):
    clean = {k: v for k, v in params.items() if v not in (None, "")}
    return f"{server.rstrip('/')}/ogc/collections/{collection}/items?{urlencode(clean)}"


def get_json(url, feedback=None):
    """Blocking GET (safe to call from a QgsTask worker thread)."""
    req = QNetworkRequest(QUrl(url))
    req.setRawHeader(b"Accept", b"application/geo+json, application/json")
    blocking = QgsBlockingNetworkRequest()
    err = blocking.get(req, False, feedback)
    reply = blocking.reply()
    body = bytes(reply.content())
    if err != QgsBlockingNetworkRequest.ErrorCode.NoError:
        msg = blocking.errorMessage()
        try:
            msg = json.loads(body).get("error", msg)
        except (ValueError, AttributeError):
            pass
        raise ApiError(msg)
    try:
        return json.loads(body)
    except ValueError as e:
        raise ApiError(f"Invalid JSON from {url}: {e}") from e


def next_link(page):
    for link in page.get("links", []):
        if link.get("rel") == "next":
            return link.get("href")
    return None


def geocode(server, query):
    """Returns [(label, (west, south, east, north))] via the server's Nominatim proxy."""
    url = f"{server.rstrip('/')}/api/geocode?{urlencode({'q': query})}"
    out = []
    # Nominatim's first hit is often a station or street; prefer the most important place.
    hits = sorted(get_json(url) or [], key=lambda r: -float(r.get("importance") or 0))
    for r in hits:
        bb = r.get("boundingbox")
        if bb and len(bb) == 4:
            s, n, w, e = (float(x) for x in bb)
            out.append((r.get("display_name", query), (w, s, e, n)))
    return out
