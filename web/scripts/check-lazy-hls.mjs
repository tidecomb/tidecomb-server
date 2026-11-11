// Asserts that hls.js stays out of the bundle every visitor downloads.
//
// The transcode fallback (src/hlsfallback.ts) is only affordable because
// the ~600 kB library behind it is fetched by the one browser that
// already failed to play a file, and by nobody else. That is a property
// of *how it is imported*, and a single stray `import Hls from "hls.js"`
// added later — for a type, for a constant, for anything — would fold it
// into the entry chunk and silently make every page load half a megabyte
// heavier. Nothing else in the build would complain.
//
// So this runs after `vite build` and checks the two things that claim
// rests on:
//
//   1. no chunk the entry HTML loads or preloads contains hls.js, and
//   2. hls.js is in some other chunk, i.e. it is still being bundled at
//      all rather than quietly dropped along with the feature.
//
// The marker is an hls.js event name, which is a string literal in the
// library's own API and therefore survives minification.
import { readFileSync, readdirSync } from "node:fs";
import { join } from "node:path";

const DIST = new URL("../dist/", import.meta.url).pathname;
const MARKER = "hlsMediaAttaching";

const html = readFileSync(join(DIST, "index.html"), "utf8");
// Everything index.html pulls in up front: the entry module, plus any
// stylesheet or modulepreload Vite decided to hint.
const eager = [...html.matchAll(/(?:src|href)="\/assets\/([^"]+)"/g)].map((m) => m[1]);

const assets = readdirSync(join(DIST, "assets"));
const withHls = assets.filter(
  (f) => f.endsWith(".js") && readFileSync(join(DIST, "assets", f), "utf8").includes(MARKER)
);

const fail = (msg) => {
  console.error(`\ncheck-lazy-hls: ${msg}\n`);
  process.exit(1);
};

if (withHls.length === 0) {
  fail(
    `no built chunk contains hls.js (looked for ${MARKER}). Either the ` +
      `transcode fallback was removed — in which case delete this check — or ` +
      `the dependency is broken.`
  );
}
const eagerHls = withHls.filter((f) => eager.includes(f));
if (eagerHls.length > 0) {
  fail(
    `hls.js is in a chunk the page loads up front (${eagerHls.join(", ")}). ` +
      `Every visitor now downloads it, including the browsers that direct-play ` +
      `and never use the fallback. Look for a static import of "hls.js" — only ` +
      `the dynamic import() in src/hlsfallback.ts may reference it.`
  );
}

const kb = (f) => Math.round(readFileSync(join(DIST, "assets", f)).length / 1024);
console.log(
  `check-lazy-hls: ok — hls.js is lazy (${withHls
    .map((f) => `${f} ${kb(f)} kB`)
    .join(", ")}), fetched only when direct play fails.`
);
