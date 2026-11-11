package photoconvert

import "math"

// Quality is perceptual, and the encoders' numbers are not.
//
// A caller asking for 85 means what everyone means by "quality 85": the
// JPEG scale, where 85 is a good photo and 100 is wasteful. libjpeg takes
// that literally, so JPEG needs no translation.
//
// HEIC does, badly. libheif turns its "quality" straight into an x265 CRF:
//
//	crf = (100 - quality) / 2
//
// so 85 asks for **CRF 7.5** — near-lossless video-grade encoding. Measured
// on a real 18 MP Canon CR2: 15.2 MB and 7.1 s per file, against 1.6 MB for
// the full-resolution JPEG the camera itself wrote. Apple's sips is
// inflated on the same scale, if less violently. Shipping the perceptual
// number straight through made "convert to save space" produce files barely
// smaller than the RAW they replaced.
//
// The band still images actually want is CRF ~22 (transparent) to ~31
// (soft but honest). encoderQuality maps onto it linearly through the two
// ends of the dashboard's preset range, 92 → CRF 22 and 75 → CRF 31, which
// puts the default 85 at CRF ~26.
//
// Measured on a second, sharper CR2 from the same camera — a mallard, so
// fine feather detail against smooth water, which is what actually exposes
// a codec (the 23.8 MB original; the camera's own full-res JPEG is 1.4 MB):
//
//	perceptual 92 → CRF 22   → 3.1 MB
//	perceptual 85 → CRF 25.5 → 1.6 MB
//	perceptual 75 → CRF 31   → 0.2 MB
//
// The anchors are where they are because the pixels were looked at, not
// because the numbers are round: at 100% the feather barbs survive all
// three, water shows no banding at any of them, and CRF 34 — the first
// low anchor tried — is where the barbs go visibly waxy.
// The mapping is anchored at the dashboard's outer two presets and
// interpolated between (and beyond) them, so the middle preset — and any
// number an API client picks — falls out of the same line.
//
// Read the CRF names carefully: **CRF runs backwards to quality**. The
// "High quality" preset gets the *lowest* CRF, because a lower CRF spends
// more bits. Naming these after the CRF's magnitude rather than the preset
// they serve is how this reads as two settings instead of three.
const (
	qualityPresetHigh = 92 // dashboard "High"
	qualityPresetLow  = 75 // dashboard "Low"

	crfAtPresetHigh = 22.0 // best quality, largest files
	crfAtPresetLow  = 31.0 // softest, smallest files
)

// encoderQuality translates a perceptual 1..100 quality into the number a
// given encoder wants for a given format.
func encoderQuality(f Format, perceptual int) int {
	if f != HEIC {
		return perceptual
	}
	slope := (crfAtPresetLow - crfAtPresetHigh) / float64(qualityPresetLow-qualityPresetHigh) // negative
	crf := crfAtPresetHigh + slope*float64(perceptual-qualityPresetHigh)
	// libheif's own conversion, inverted: quality = 100 - 2*crf.
	q := int(math.Round(100 - 2*crf))
	if q < 1 {
		return 1
	}
	if q > 100 {
		return 100
	}
	return q
}
