// SagarSetu moderation console. No framework and no inline scripts (CSP:
// script-src 'self'), so this file is all the JavaScript there is.
"use strict";

const BASEMAP = "https://tiles.openfreemap.org/styles/positron";
const SEVERITY_COLOURS = ["match", ["get", "max_severity"], 4, "#b40426", 3, "#e8590c", 2, "#f2b134", "#4c78a8"];

function initMap(el) {
  if (!window.maplibregl) return;
  const [lon, lat] = (el.dataset.center || "80.27,13.08").split(",").map(Number);
  const map = new maplibregl.Map({
    container: el, style: BASEMAP, center: [lon, lat], zoom: Number(el.dataset.zoom || 5),
    attributionControl: { compact: true },
  });
  map.addControl(new maplibregl.NavigationControl({ showCompass: false }));

  map.on("load", () => {
    if (el.dataset.tiles) {
      // Active incidents as vector tiles from Martin, proxied through this
      // console so Martin is never exposed and requests carry the session.
      map.addSource("incidents", {
        type: "vector",
        tiles: [location.origin + el.dataset.tiles],
        minzoom: 0, maxzoom: 14,
      });
      map.addLayer({
        id: "incidents", type: "circle", source: "incidents", "source-layer": "incidents_map",
        paint: {
          "circle-color": SEVERITY_COLOURS,
          "circle-radius": ["interpolate", ["linear"], ["get", "hotspot_score"], 0, 5, 10, 18, 40, 30],
          "circle-opacity": 0.75, "circle-stroke-color": "#fff", "circle-stroke-width": 1,
        },
      });
      map.on("click", "incidents", (e) => {
        const id = e.features[0] && e.features[0].properties.id;
        if (id) location.href = "/incidents/" + id;
      });
      map.on("mouseenter", "incidents", () => (map.getCanvas().style.cursor = "pointer"));
      map.on("mouseleave", "incidents", () => (map.getCanvas().style.cursor = ""));
    }
    if (el.dataset.geojson) {
      // The incident's member reports at their precise positions.
      map.addSource("reports", { type: "geojson", data: el.dataset.geojson });
      map.addLayer({
        id: "reports", type: "circle", source: "reports",
        paint: {
          "circle-color": ["match", ["get", "severity"], 4, "#b40426", 3, "#e8590c", 2, "#f2b134", "#4c78a8"],
          "circle-radius": 6, "circle-stroke-color": "#fff", "circle-stroke-width": 1.5,
        },
      });
    }
  });
}

// Refresh the queue table without a full reload.
function autoRefresh(tbody) {
  const url = tbody.dataset.refresh;
  setInterval(async () => {
    if (document.hidden) return;
    try {
      const r = await fetch(url, { credentials: "same-origin", headers: { Accept: "text/html" } });
      if (r.ok) tbody.innerHTML = await r.text(); // server-rendered, auto-escaped by html/template
      else if (r.status === 401 || r.redirected) location.reload(); // session expired
    } catch (_) { /* offline: keep the current table */ }
  }, 10000);
}

document.addEventListener("DOMContentLoaded", () => {
  const map = document.getElementById("map");
  if (map) initMap(map);
  const rows = document.getElementById("queue-rows");
  if (rows) autoRefresh(rows);
});
