import { useRef, useState } from "react";
import type { CSSProperties, PointerEvent as ReactPointerEvent } from "react";

// usePaneWidth drives a two-pane editor's draggable divider (.editor-split
// / .editor-split-divider): the right pane's width is the viewer's to set,
// remembered per browser under its own key, and clamped so both columns
// stay usable. Shared by the subtitle and chapter editors so the drag
// behaviour lives in one place.
//
// A drag writes --pane-w straight onto the body element (no React render
// per pointer move — the subtitle editor re-measures every cue's textarea
// on a committed width change) and commits to state + localStorage only on
// release. Double-click on the divider resets to the default.
export function usePaneWidth({
  storageKey,
  defaultW,
  minW,
  leftMin = 360,
}: {
  storageKey: string;
  defaultW: number;
  minW: number;
  leftMin?: number;
}) {
  const [paneW, setPaneW] = useState(() => {
    try {
      const n = Number(localStorage.getItem(storageKey));
      return n >= minW ? n : defaultW;
    } catch {
      return defaultW;
    }
  });
  const bodyRef = useRef<HTMLDivElement>(null);
  const dragW = useRef<number | null>(null);

  const clamp = (w: number) => {
    const total = bodyRef.current?.getBoundingClientRect().width ?? Infinity;
    return Math.round(Math.max(minW, Math.min(w, total - leftMin)));
  };
  const commit = (w: number) => {
    setPaneW(w);
    try {
      localStorage.setItem(storageKey, String(w));
    } catch {
      // Private window or blocked storage: the width just isn't remembered.
    }
  };

  const dividerProps = {
    role: "separator",
    "aria-orientation": "vertical" as const,
    onPointerDown: (e: ReactPointerEvent<HTMLDivElement>) => {
      e.preventDefault();
      e.currentTarget.setPointerCapture(e.pointerId);
      dragW.current = paneW;
    },
    onPointerMove: (e: ReactPointerEvent<HTMLDivElement>) => {
      const body = bodyRef.current;
      if (dragW.current === null || !body) return;
      const w = clamp(body.getBoundingClientRect().right - e.clientX);
      dragW.current = w;
      body.style.setProperty("--pane-w", `${w}px`);
    },
    onPointerUp: () => {
      if (dragW.current !== null) commit(dragW.current);
      dragW.current = null;
    },
    onPointerCancel: () => {
      if (dragW.current !== null) commit(dragW.current);
      dragW.current = null;
    },
    onDoubleClick: () => {
      // Set, not removed: if the width already equals the default, the
      // state update renders nothing and a removed property would fall
      // back to the stylesheet's value rather than this editor's default.
      const w = clamp(defaultW);
      bodyRef.current?.style.setProperty("--pane-w", `${w}px`);
      commit(w);
    },
  };

  const bodyStyle = { "--pane-w": `${paneW}px` } as CSSProperties;

  return { paneW, bodyRef, bodyStyle, dividerProps };
}
