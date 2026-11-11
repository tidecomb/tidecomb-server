// Map-search: a self-contained location filter. It plots one dot per
// geotagged file in the current result set (density reads as "where
// these files are from"), lets you pan/zoom, and turns the visible
// rectangle into a bbox filter via "Search this area". No map library
// and no tile server — a hand-drawn canvas with a Web Mercator
// projection keeps it CSP-safe and offline.
import { useCallback, useEffect, useRef, useState } from "react";
import { api, MapPoint, SearchParams, pointsParams } from "./api";

// --- Web Mercator projection (world pixels at a given zoom) ---
// worldSize is the width/height of the whole map in pixels; standard
// slippy-map tiles are 256px at zoom 0, doubling each level.
const TILE = 256;
const MAX_LAT = 85.05112878; // Mercator clamps near the poles

function worldSize(zoom: number) {
  return TILE * Math.pow(2, zoom);
}
function lonToWorldX(lon: number, zoom: number) {
  return ((lon + 180) / 360) * worldSize(zoom);
}
function latToWorldY(lat: number, zoom: number) {
  const s = Math.sin((Math.min(Math.max(lat, -MAX_LAT), MAX_LAT) * Math.PI) / 180);
  const y = 0.5 - Math.log((1 + s) / (1 - s)) / (4 * Math.PI);
  return y * worldSize(zoom);
}
function worldXToLon(x: number, zoom: number) {
  return (x / worldSize(zoom)) * 360 - 180;
}
function worldYToLat(y: number, zoom: number) {
  const n = Math.PI - (2 * Math.PI * y) / worldSize(zoom);
  return (180 / Math.PI) * Math.atan(0.5 * (Math.exp(n) - Math.exp(-n)));
}

interface ViewState {
  lon: number; // center longitude
  lat: number; // center latitude
  zoom: number;
}

// Basemap: world coastlines/country borders + US state lines, as flat
// polylines ([lon,lat] pairs). Served from /basemap.json (bundled static
// asset, same-origin — CSP-safe) and cached across mounts.
interface Basemap {
  coast: number[][][];
  states: number[][][];
}
let basemapCache: Basemap | null = null;

// fitPoints returns the view that frames all points with a little margin,
// or a whole-world view when there is nothing to fit.
function fitPoints(points: MapPoint[], w: number, h: number): ViewState {
  if (points.length === 0 || w === 0 || h === 0) {
    return { lon: 0, lat: 20, zoom: 1 };
  }
  let minLon = 180, maxLon = -180, minLat = 90, maxLat = -90;
  for (const p of points) {
    minLon = Math.min(minLon, p.lon);
    maxLon = Math.max(maxLon, p.lon);
    minLat = Math.min(minLat, p.lat);
    maxLat = Math.max(maxLat, p.lat);
  }
  const lon = (minLon + maxLon) / 2;
  const lat = (minLat + maxLat) / 2;
  // Find the largest zoom at which the whole span fits in the viewport.
  let zoom = 1;
  for (let z = 18; z >= 1; z--) {
    const dx = Math.abs(lonToWorldX(maxLon, z) - lonToWorldX(minLon, z));
    const dy = Math.abs(latToWorldY(minLat, z) - latToWorldY(maxLat, z));
    if (dx <= w * 0.85 && dy <= h * 0.85) {
      zoom = z;
      break;
    }
  }
  return { lon, lat, zoom };
}

export function MapSearch({
  library,
  params,
  hasArea,
  onSearchArea,
  onClear,
}: {
  // Undefined at the cross-library scope: the dots then come from every
  // library the caller can read.
  library?: string;
  // params is the browse view's active filter set. The dots honor it
  // (minus bbox — see pointsParams) so the map answers "where were
  // *these* files taken?" rather than plotting the whole library.
  params: SearchParams;
  hasArea: boolean;
  onSearchArea: (bbox: string) => void;
  onClear: () => void;
}) {
  const canvasRef = useRef<HTMLCanvasElement>(null);
  const wrapRef = useRef<HTMLDivElement>(null);
  const [points, setPoints] = useState<MapPoint[]>([]);
  // Files represented, which is not points.length once the server groups.
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [size, setSize] = useState({ w: 0, h: 0 });
  const view = useRef<ViewState>({ lon: 0, lat: 20, zoom: 1 });
  const [basemap, setBasemap] = useState<Basemap | null>(basemapCache);
  const [, forceRedraw] = useState(0);
  const redraw = useCallback(() => forceRedraw((n) => n + 1), []);

  // Load the bundled basemap once (cached across mounts). The map works
  // without it (dots + graticule); this just adds geographic context.
  useEffect(() => {
    if (basemapCache) return;
    let live = true;
    fetch("/basemap.json")
      .then((r) => (r.ok ? r.json() : null))
      .then((b: Basemap | null) => {
        if (b && live) {
          basemapCache = b;
          setBasemap(b);
        }
      })
      .catch(() => {});
    return () => {
      live = false;
    };
  }, []);

  // The filters the dots honor, and their query string. The string is
  // the effect dependency on purpose: the call site rebuilds params on
  // every render, so an object dep would refetch forever, while a string
  // compares by value.
  const scope = pointsParams(params);
  const scoped = Object.keys(scope).length > 0;
  const qs = new URLSearchParams(
    scope as Record<string, string>
  ).toString();

  // Load the geotagged points matching those filters.
  useEffect(() => {
    let live = true;
    setLoading(true);
    api
      .points(library, qs)
      .then((r) => {
        if (!live) return;
        setPoints(r.points);
        setTotal(r.total ?? r.points.length);
        setLoading(false);
      })
      .catch((e) => {
        if (!live) return;
        setError(String((e as Error).message ?? e));
        setLoading(false);
      });
    return () => {
      live = false;
    };
  }, [library, qs]);

  // Track the container size (canvas fills it).
  useEffect(() => {
    const el = wrapRef.current;
    if (!el) return;
    const ro = new ResizeObserver(() => {
      setSize({ w: el.clientWidth, h: el.clientHeight });
    });
    ro.observe(el);
    setSize({ w: el.clientWidth, h: el.clientHeight });
    return () => ro.disconnect();
  }, []);

  // Once points and a real size are known, frame them.
  useEffect(() => {
    if (!loading && size.w > 0) {
      view.current = fitPoints(points, size.w, size.h);
      redraw();
    }
  }, [loading, points, size.w, size.h, redraw]);

  // Draw the map: background, graticule, and one alpha dot per point.
  useEffect(() => {
    const canvas = canvasRef.current;
    if (!canvas || size.w === 0) return;
    const dpr = window.devicePixelRatio || 1;
    canvas.width = size.w * dpr;
    canvas.height = size.h * dpr;
    const ctx = canvas.getContext("2d");
    if (!ctx) return;
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);

    const { lon, lat, zoom } = view.current;
    const originX = lonToWorldX(lon, zoom) - size.w / 2;
    const originY = latToWorldY(lat, zoom) - size.h / 2;
    const sx = (lo: number) => lonToWorldX(lo, zoom) - originX;
    const sy = (la: number) => latToWorldY(la, zoom) - originY;

    const style = getComputedStyle(canvas);
    const bg = style.getPropertyValue("--map-bg") || "#0b1020";
    const grid = style.getPropertyValue("--map-grid") || "rgba(255,255,255,0.08)";
    const dot = style.getPropertyValue("--map-dot") || "rgba(90,170,255,0.55)";
    const coastColor = style.getPropertyValue("--map-coast") || "rgba(150,170,200,0.55)";
    const stateColor = style.getPropertyValue("--map-state") || "rgba(130,150,180,0.3)";

    ctx.fillStyle = bg;
    ctx.fillRect(0, 0, size.w, size.h);

    // Graticule: meridians/parallels at a spacing sensible for the zoom.
    const step = zoom < 3 ? 30 : zoom < 5 ? 10 : zoom < 7 ? 2 : zoom < 10 ? 0.5 : 0.1;
    ctx.strokeStyle = grid;
    ctx.lineWidth = 1;
    ctx.beginPath();
    for (let g = -180; g <= 180; g += step) {
      const x = sx(g);
      if (x >= 0 && x <= size.w) {
        ctx.moveTo(x, 0);
        ctx.lineTo(x, size.h);
      }
    }
    for (let g = -80; g <= 80; g += step) {
      const y = sy(g);
      if (y >= 0 && y <= size.h) {
        ctx.moveTo(0, y);
        ctx.lineTo(size.w, y);
      }
    }
    ctx.stroke();

    // Basemap: coastlines/borders, then (fainter) US state lines.
    if (basemap) {
      const drawLines = (lines: number[][][], color: string, width: number) => {
        ctx.strokeStyle = color;
        ctx.lineWidth = width;
        ctx.beginPath();
        for (const line of lines) {
          for (let i = 0; i < line.length; i++) {
            const x = sx(line[i][0]);
            const y = sy(line[i][1]);
            if (i === 0) ctx.moveTo(x, y);
            else ctx.lineTo(x, y);
          }
        }
        ctx.stroke();
      };
      drawLines(basemap.states, stateColor, 0.6);
      drawLines(basemap.coast, coastColor, 1);
    }

    // Dots: semi-transparent, so overlapping media reads as denser. Where the
    // server has grouped, the overplotting that used to produce that density
    // is gone — so the count it sends back grows the dot instead, which is the
    // same reading by other means and is the cluster badge this plan deferred.
    //
    // Square root, because the eye reads a dot's AREA as quantity: scaling the
    // radius linearly would make a cell of 100 look a hundred times heavier
    // than it is. Clamped so one dense cluster cannot swallow the map.
    ctx.fillStyle = dot;
    for (const p of points) {
      const r = 3 * Math.min(3, Math.max(1, Math.sqrt(p.count ?? 1) / 2));
      const x = sx(p.lon);
      const y = sy(p.lat);
      if (x < -r || x > size.w + r || y < -r || y > size.h + r) continue;
      ctx.beginPath();
      ctx.arc(x, y, r, 0, Math.PI * 2);
      ctx.fill();
    }

    // Selection rectangle being drawn.
    const d = drag.current;
    if (d && d.mode === "draw") {
      const rx = Math.min(d.x0, d.x1);
      const ry = Math.min(d.y0, d.y1);
      const rw = Math.abs(d.x1 - d.x0);
      const rh = Math.abs(d.y1 - d.y0);
      ctx.fillStyle = "rgba(79,156,249,0.15)";
      ctx.fillRect(rx, ry, rw, rh);
      ctx.strokeStyle = "rgba(79,156,249,0.9)";
      ctx.lineWidth = 1.5;
      ctx.strokeRect(rx, ry, rw, rh);
    }
  });

  // --- interaction ---
  // Plain drag draws a selection box (the region to search); Shift-drag
  // pans; two-finger scroll / wheel zooms. A touchpad has no wheel button,
  // so panning is Shift-drag and the box is the primary gesture.
  const drag = useRef<
    | { mode: "pan"; x: number; y: number }
    | { mode: "draw"; x0: number; y0: number; x1: number; y1: number }
    | null
  >(null);

  const localXY = (e: React.PointerEvent) => {
    const rect = canvasRef.current!.getBoundingClientRect();
    return { x: e.clientX - rect.left, y: e.clientY - rect.top };
  };

  const onPointerDown = (e: React.PointerEvent) => {
    (e.target as HTMLElement).setPointerCapture(e.pointerId);
    const { x, y } = localXY(e);
    drag.current = e.shiftKey
      ? { mode: "pan", x: e.clientX, y: e.clientY }
      : { mode: "draw", x0: x, y0: y, x1: x, y1: y };
  };
  const onPointerMove = (e: React.PointerEvent) => {
    const d = drag.current;
    if (!d) return;
    if (d.mode === "pan") {
      const dx = e.clientX - d.x;
      const dy = e.clientY - d.y;
      d.x = e.clientX;
      d.y = e.clientY;
      const { lon, lat, zoom } = view.current;
      view.current = {
        zoom,
        lon: worldXToLon(lonToWorldX(lon, zoom) - dx, zoom),
        lat: worldYToLat(latToWorldY(lat, zoom) - dy, zoom),
      };
    } else {
      const { x, y } = localXY(e);
      d.x1 = x;
      d.y1 = y;
    }
    redraw();
  };
  const onPointerUp = (e: React.PointerEvent) => {
    (e.target as HTMLElement).releasePointerCapture?.(e.pointerId);
    const d = drag.current;
    drag.current = null;
    if (d && d.mode === "draw" && Math.abs(d.x1 - d.x0) > 8 && Math.abs(d.y1 - d.y0) > 8) {
      searchScreenBox(d.x0, d.y0, d.x1, d.y1); // a real box → search it
    } else {
      redraw(); // a click / tiny drag: just clear any preview
    }
  };

  const onWheel = (e: React.WheelEvent) => {
    const canvas = canvasRef.current;
    if (!canvas) return;
    const rect = canvas.getBoundingClientRect();
    const cx = e.clientX - rect.left;
    const cy = e.clientY - rect.top;
    const { lon, lat, zoom } = view.current;
    // Geo point currently under the cursor.
    const originX = lonToWorldX(lon, zoom) - size.w / 2;
    const originY = latToWorldY(lat, zoom) - size.h / 2;
    const curLon = worldXToLon(originX + cx, zoom);
    const curLat = worldYToLat(originY + cy, zoom);
    const nz = Math.min(18, Math.max(1, zoom - Math.sign(e.deltaY) * 0.5));
    // Recenter so the same geo point stays under the cursor after zooming.
    const nOriginX = lonToWorldX(curLon, nz) - cx;
    const nOriginY = latToWorldY(curLat, nz) - cy;
    view.current = {
      zoom: nz,
      lon: worldXToLon(nOriginX + size.w / 2, nz),
      lat: worldYToLat(nOriginY + size.h / 2, nz),
    };
    redraw();
  };

  // Convert a rectangle in canvas pixels to a bbox and hand it to browse.
  const searchScreenBox = (x0: number, y0: number, x1: number, y1: number) => {
    const { lon, lat, zoom } = view.current;
    const originX = lonToWorldX(lon, zoom) - size.w / 2;
    const originY = latToWorldY(lat, zoom) - size.h / 2;
    const lo = (x: number) => worldXToLon(originX + x, zoom);
    const la = (y: number) => worldYToLat(originY + y, zoom);
    const minLon = Math.max(-180, Math.min(lo(x0), lo(x1)));
    const maxLon = Math.min(180, Math.max(lo(x0), lo(x1)));
    const maxLat = Math.min(MAX_LAT, Math.max(la(y0), la(y1)));
    const minLat = Math.max(-MAX_LAT, Math.min(la(y0), la(y1)));
    const f = (n: number) => n.toFixed(6);
    onSearchArea(`${f(minLon)},${f(minLat)},${f(maxLon)},${f(maxLat)}`);
  };

  // The "Search this area" button uses the whole visible viewport.
  const searchArea = () => searchScreenBox(0, 0, size.w, size.h);

  // Zoom around the map center (used by the +/- buttons, for devices whose
  // scroll gesture the map can't read).
  const zoomBy = (d: number) => {
    const v = view.current;
    view.current = { ...v, zoom: Math.min(18, Math.max(1, v.zoom + d)) };
    redraw();
  };

  const resetView = () => {
    view.current = fitPoints(points, size.w, size.h);
    redraw();
  };

  return (
    <div className="map-search">
      <div className="map-head">
        <span className="map-count">
          {loading
            ? "loading…"
            : scoped
              ? `${total} geotagged in current filters`
              : `${total} geotagged`}
        </span>
        <div className="map-actions">
          <button onClick={resetView} disabled={loading || points.length === 0}>
            Fit all
          </button>
          <button onClick={onClear} disabled={!hasArea} title="Remove the map-area filter">
            Clear area
          </button>
          <button className="primary" onClick={searchArea} disabled={loading}>
            Search this area
          </button>
        </div>
      </div>
      {error ? (
        <div className="empty">{error}</div>
      ) : (
        <div className="map-canvas-wrap" ref={wrapRef}>
          <canvas
            ref={canvasRef}
            style={{ width: "100%", height: "100%", touchAction: "none", cursor: "crosshair" }}
            onPointerDown={onPointerDown}
            onPointerMove={onPointerMove}
            onPointerUp={onPointerUp}
            onWheel={onWheel}
          />
          <div className="map-zoom">
            <button type="button" aria-label="Zoom in" onClick={() => zoomBy(1)}>
              +
            </button>
            <button type="button" aria-label="Zoom out" onClick={() => zoomBy(-1)}>
              −
            </button>
          </div>
          {!loading && points.length === 0 && (
            <div className="map-empty">
              {scoped
                ? "No geotagged files match the current filters."
                : library
                  ? "No geotagged files in this library."
                  : "No geotagged files in any library you can read."}
            </div>
          )}
        </div>
      )}
      <p className="hint map-hint">
        Drag a box to search that area. Shift-drag to pan, scroll or the +/−
        buttons to zoom. Or frame a region and use “Search this area”.
      </p>
    </div>
  );
}
