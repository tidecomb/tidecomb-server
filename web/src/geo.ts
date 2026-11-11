// Coordinates are typed, read and pasted as "latitude, longitude", in that
// order. The stored form is the opposite: a GeoJSON point is
// [longitude, latitude], and the `bbox` filter param is lon-first too.
//
// Both orders are correct in their own layer and neither can change, so the
// transposition is caught at the boundary instead. Everything that turns user
// text into coordinates, or coordinates back into user text, goes through this
// file rather than doing it inline — the same rule internal/geo/coords.go
// applies on the server, and this is its mirror.

// parseCoordinates reads a capture location the user typed or pasted.
//
// It is tolerant about the shape of the pair, because the point is to accept a
// paste — comma or space separated, optionally parenthesized, optionally with
// a trailing "/" from a geo: URI, and with hemisphere letters allowed in place
// of a sign. It is strict about what the pair means: both halves must parse
// and both must be in range.
//
// Returns an error message rather than throwing, because the caller renders it
// beside the field. Degrees/minutes/seconds is rejected by name instead of
// being guessed at: it is a plausible paste, and misreading one would write a
// wrong location permanently into the file.
//
// The server revalidates all of this — see photowrite.Fields.Validate. This
// exists so the user hears about a typo before a bulk write starts, not to be
// the gate.
export function parseCoordinates(input: string): { lat: number; lon: number } | { error: string } {
  let t = input.trim().replace(/^[([]|[)\]]$/g, "").trim();
  t = t.replace(/\/$/, "").trim();
  if (!t) return { error: "Enter a location, or leave blank to clear it." };
  if (/[°'"′″]/.test(t)) {
    return {
      error: 'Use decimal degrees (e.g. "41.40338, 2.17403"), not degrees/minutes/seconds.',
    };
  }
  const parts = t.includes(",") ? splitFirst(t, ",") : t.split(/\s+/);
  if (parts.length !== 2) {
    return { error: 'Enter "latitude, longitude" in decimal degrees — e.g. 41.40338, 2.17403' };
  }
  const lat = parseDegrees(parts[0], "NS");
  if (typeof lat === "string") return { error: `Latitude: ${lat}` };
  const lon = parseDegrees(parts[1], "EW");
  if (typeof lon === "string") return { error: `Longitude: ${lon}` };
  if (Math.abs(lat) > 90) return { error: `Latitude ${lat} is out of range (-90 to 90).` };
  if (Math.abs(lon) > 180) return { error: `Longitude ${lon} is out of range (-180 to 180).` };
  return { lat, lon };
}

function splitFirst(s: string, sep: string): string[] {
  const i = s.indexOf(sep);
  return [s.slice(0, i), s.slice(i + sep.length)];
}

// parseDegrees reads one half of the pair: a signed decimal, optionally
// carrying a hemisphere letter on either side. A letter and a negative sign
// are not allowed to disagree — one of the two is a mistake, and guessing
// which would put the pin in the wrong place.
function parseDegrees(field: string, hemispheres: string): number | string {
  let v = field.trim();
  if (!v) return "missing.";
  let hemi = "";
  const last = v.slice(-1).toUpperCase();
  const first = v.slice(0, 1).toUpperCase();
  if (hemispheres.includes(last)) {
    hemi = last;
    v = v.slice(0, -1).trim();
  } else if (hemispheres.includes(first)) {
    hemi = first;
    v = v.slice(1).trim();
  }
  // Number() accepts "" and " " as 0 and accepts hex/exponent forms; require
  // a plain decimal so a half-typed value is an error rather than the equator.
  if (!/^[+-]?(\d+\.?\d*|\.\d+)$/.test(v)) return `"${field.trim()}" is not a decimal number.`;
  const n = Number(v);
  if (hemi && n < 0) return `"${field.trim()}" gives the sign twice, and they disagree.`;
  return hemi === "S" || hemi === "W" ? -n : n;
}

// formatCoordinates renders a location the way parseCoordinates accepts it,
// latitude first, so a value read off a file can be shown in an edit field and
// saved back unchanged. Five decimals is about a metre — finer than any
// consumer GPS, and what the detail view has always displayed.
export function formatCoordinates(lat: number, lon: number): string {
  return `${lat.toFixed(5)}, ${lon.toFixed(5)}`;
}

// GPS_PLACEHOLDER is the example shown in an empty location field. It is a
// real, recognizable coordinate rather than "lat, lon" so the expected format
// is visible at a glance.
export const GPS_PLACEHOLDER = "41.40338, 2.17403";

// GPS_HINT is the label beside the field. It names the separator explicitly
// because a space has always been accepted and nobody could tell: the
// placeholder shows a comma, so the comma reads as required, and the first
// person to use this assumed a space-separated value had been rejected when
// the actual failure was elsewhere. Decimal degrees are conventionally written
// space-separated, so this is the form people arrive with.
export const GPS_HINT = "latitude then longitude — comma or space";
