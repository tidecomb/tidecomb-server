# License texts in the app

`../licenses.py` writes `Tidecomb Server.app/Contents/Resources/licenses/` at build time. The texts come from the
pinned downloads that are bundled, or from their pinned source, so they follow the versions; none is kept by hand,
except:

| File here | Why |
|---|---|
| `exiftool-Artistic-LICENSE.txt` | ExifTool's package states its terms but holds no Artistic License text |

What each component needs is in `../pins.json` (`license_files`, `source_license_files`,
`source_license_blocks`). `../check_bundle.py` fails the build's verification when a text, a Go or Rust notice, or a
source entry is missing, and `../test_gates.py` shows it failing.

Where to get the source is in `SOURCES.txt` beside the texts: links and checksums, written by `../sources.py`.
