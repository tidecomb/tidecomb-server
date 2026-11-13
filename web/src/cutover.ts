// Temporary (TC-0181): this browser's settings were saved under keys
// starting "mm-" / "mm_" before the rename. Copy each to its "tc" name once,
// unless the new one already exists, and remove the old one, so a dashboard
// that was set up keeps its volume, views, grid sizes and column widths.
//
// Runs at module load and is main.tsx's first import, so it finishes before
// any other module reads a setting. Delete this file and its import once the
// maintainer's browsers have each loaded every server's dashboard once.
function migrateSettingKeys(): void {
  let store: Storage;
  try {
    store = window.localStorage;
  } catch {
    return; // storage blocked (private window): nothing to carry over
  }
  const old: string[] = [];
  for (let i = 0; i < store.length; i++) {
    const k = store.key(i);
    if (k && (k.startsWith("mm-") || k.startsWith("mm_"))) old.push(k);
  }
  for (const k of old) {
    try {
      const next = "tc" + k.slice(2);
      const v = store.getItem(k);
      if (v !== null && store.getItem(next) === null) store.setItem(next, v);
      store.removeItem(k);
    } catch {
      // Quota or a locked store: leave this key for the next load.
    }
  }
}

migrateSettingKeys();
