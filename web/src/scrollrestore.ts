import { RefObject, useLayoutEffect, useRef } from "react";

// Scroll restoration for the browse and collection views. Opening a file
// navigates to its own route, which unmounts the list's scroll container
// (a sibling branch of App's route ternary); coming back remounts it at
// the top. The loaded results themselves survive in App state — only the
// scroll position is lost — so all this needs to do is remember where the
// container was and put it back.
//
// The store is module-level on purpose: the component remounts, but the
// module does not, so the last position outlives the unmount. Keyed by the
// view's route string, a new query (new key) simply has no saved entry and
// starts at the top, which is what a fresh search should do.
const scrollByKey: Record<string, number> = {};

// useScrollRestore wires an existing scroll container (identified by `ref`)
// to save/restore under `key`. Attach the returned `onScroll` to the same
// element the ref points at.
export function useScrollRestore(key: string, ref: RefObject<HTMLElement>) {
  // While we are re-applying the saved offset, the container may still be
  // too short to reach it (a collection reloads its members asynchronously),
  // so the browser clamps scrollTop to a smaller value. Ignore scroll events
  // during that window, or the clamp would overwrite the target we are
  // trying to restore.
  const restoring = useRef(false);

  const onScroll = () => {
    if (restoring.current) return;
    const el = ref.current;
    if (el) scrollByKey[key] = el.scrollTop;
  };

  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const target = scrollByKey[key] ?? 0;
    if (target <= 0) return;

    restoring.current = true;
    const apply = () => {
      if (!ref.current) return;
      ref.current.scrollTop = target;
    };
    apply();

    // Content can arrive after mount (async-loaded lists grow the height),
    // so re-apply as the container resizes until it is tall enough to hold
    // the target, then stop listening and let normal saves resume.
    const ro = new ResizeObserver(() => {
      apply();
      if (ref.current && ref.current.scrollTop >= target - 1) stop();
    });
    ro.observe(el);

    // Backstop: never leave saves suppressed if the content never grows
    // enough (e.g. items were deleted while away).
    const timer = window.setTimeout(stop, 2000);

    function stop() {
      ro.disconnect();
      window.clearTimeout(timer);
      restoring.current = false;
    }
    return stop;
  }, [key]);

  return { onScroll };
}
