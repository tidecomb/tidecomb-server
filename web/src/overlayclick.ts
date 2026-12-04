// Overlay click guard: a drag released outside a dialog must not close it.
//
// A click is delivered to the nearest common ancestor of its press and its
// release. So a press inside a dialog (selecting text in a field, dragging a
// value) that is released over the dimmed background arrives as a click on
// .modal-overlay, and every dialog read that as "clicked outside" and closed,
// losing unsaved edits. Only a click whose press *also* landed on the overlay
// is a real outside click.
//
// Window capture listeners run before React's listener on the root container,
// so stopping such a click here keeps it from every overlay's onClick without
// changing any dialog. A dialog background therefore only has to carry the
// `modal-overlay` class to be covered. Installed once, from main.tsx.
let pressTarget: EventTarget | null = null;

export function installOverlayClickGuard() {
  window.addEventListener(
    "pointerdown",
    (e) => {
      pressTarget = e.target;
    },
    true
  );
  window.addEventListener(
    "click",
    (e) => {
      const t = e.target;
      if (t instanceof Element && t.classList.contains("modal-overlay") && pressTarget !== t) {
        e.stopPropagation();
      }
    },
    true
  );
}
