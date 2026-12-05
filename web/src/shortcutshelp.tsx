import { Modal } from "./components";
import { ShortcutRow } from "./shortcuts";

// ShortcutsHelp is the keyboard-shortcuts dialog: the media view's "?"
// (rows from shortcutsFor, filtered to *this* file for this viewer — a row
// for a binding that cannot fire here is left out rather than greyed, so
// the list is short enough to take in at a glance) and the chapter
// editor's ⓘ (CHAPTER_EDITOR_SHORTCUTS). The caller picks the table.
export function ShortcutsHelp({
  groups,
  title = "Keyboard shortcuts",
  onClose,
}: {
  groups: { group: string; rows: ShortcutRow[] }[];
  title?: string;
  onClose: () => void;
}) {
  return (
    <Modal title={title} onClose={onClose}>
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
