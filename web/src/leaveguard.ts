// Leave guard: a page with unsaved changes asks before the user navigates
// away from it.
//
// The dashboard's navigation is all hash changes, which cannot be cancelled,
// so the router (useHashRoute in App.tsx) asks confirmLeave() before it acts
// on one and puts the old hash back if the answer is no. A reload or a closed
// tab never reaches the router; useLeaveGuard covers those with the browser's
// own beforeunload prompt. One guard at a time: only one page is shown.
import { useEffect } from "react";

let guard: (() => boolean) | null = null;

// confirmLeave reports whether navigation may proceed: true with no guard
// set, otherwise whatever the guard's prompt answers.
export function confirmLeave(): boolean {
  return guard ? guard() : true;
}

// useLeaveGuard arms the guard while `dirty` is true.
export function useLeaveGuard(dirty: boolean, message: string) {
  useEffect(() => {
    if (!dirty) return;
    const ask = () => window.confirm(message);
    guard = ask;
    const onUnload = (e: BeforeUnloadEvent) => {
      e.preventDefault();
      // Older browsers need returnValue set; the text itself is not shown.
      e.returnValue = "";
    };
    window.addEventListener("beforeunload", onUnload);
    return () => {
      if (guard === ask) guard = null;
      window.removeEventListener("beforeunload", onUnload);
    };
  }, [dirty, message]);
}
