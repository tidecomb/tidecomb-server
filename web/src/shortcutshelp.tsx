import { Modal } from "./components";
import { shortcutsFor, ShortcutKind, ShortcutWhen } from "./shortcuts";

// ShortcutsHelp is the "?" dialog on the media view: the keys that work on
// *this* file, for this viewer, read from the one table in shortcuts.ts.
// A row for a binding that cannot fire here (chapter keys on a file with
// none, the rating digits for a viewer who cannot rate) is left out rather
// than greyed, so the list is short enough to take in at a glance.
export function ShortcutsHelp({
  kind,
  flags,
  onClose,
}: {
  kind: ShortcutKind;
  flags: Partial<Record<ShortcutWhen, boolean>>;
  onClose: () => void;
}) {
  const groups = shortcutsFor(kind, flags);
  return (
    <Modal title="Keyboard shortcuts" onClose={onClose}>
      <div className="shortcuts-help">
        {groups.map(({ group, rows }) => (
          <section key={group} className="shortcuts-group">
            <h3>{group}</h3>
            <dl>
              {rows.map((r) => (
                <div className="shortcuts-row" key={`${r.label}:${r.keys.join()}`}>
                  <dt>
                    {r.keys.map((k, i) => (
                      <span key={k}>
                        {i > 0 && <span className="shortcuts-or"> </span>}
                        <kbd>{k}</kbd>
                      </span>
                    ))}
                  </dt>
                  <dd>{r.label}</dd>
                </div>
              ))}
            </dl>
          </section>
        ))}
      </div>
    </Modal>
  );
}
