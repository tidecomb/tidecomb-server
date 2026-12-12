import { useEffect, useState } from "react";
import { api } from "./api";

// One read of /api/version per page load, shared by every caller.
let cached: Promise<string[]> | undefined;

// useCapability reports whether the server has a feature, by the name
// /api/version advertises it under; false until that answer is in, so an
// action never shows before the server is known to have it.
export function useCapability(name: string): boolean {
  const [has, setHas] = useState(false);
  useEffect(() => {
    let live = true;
    cached ??= api
      .version()
      .then((v) => v.capabilities ?? [])
      .catch(() => {
        cached = undefined; // a failed read is retried by the next caller
        return [];
      });
    cached.then((c) => live && setHas(c.includes(name)));
    return () => {
      live = false;
    };
  }, [name]);
  return has;
}
