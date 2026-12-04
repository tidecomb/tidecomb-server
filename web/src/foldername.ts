// folderNameOf suggests a library name from a path the user typed: its last
// segment, split on either separator since the server may be a Windows
// build. Only a suggestion for the Name field, never used to navigate (the
// folder picker passes the server's own crumb name instead). A root ("/",
// "C:\") or an empty path suggests nothing.
export function folderNameOf(path: string): string {
  const parts = path.trim().split(/[\\/]+/).filter(Boolean);
  if (parts.length === 0) return "";
  const last = parts[parts.length - 1];
  return /^[A-Za-z]:$/.test(last) && parts.length === 1 ? "" : last;
}
