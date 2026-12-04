// Shared pieces of the settings forms (a library's page, a collection's
// page, Add library): the label/control row, the unsaved-changes bar, and
// the table-column editor. One copy, so the forms look and behave alike.
import { availableColumns, COLUMN_DEFS, defaultColumns, InfoTip } from "./components";

// FormRow is one setting of a settings form: its label (with an optional ⓘ
// that holds the explanation) in the left column, its control in the right.
// One setting per row, so the form reads as a list rather than a run of
// controls wrapping into each other. top aligns the label with the first
// line of a tall control.
export function FormRow({
  label,
  htmlFor,
  info,
  top,
  changed,
  children,
}: {
  label: string;
  htmlFor?: string; // absent for a value shown as text, which has no control
  info?: React.ReactNode;
  top?: boolean;
  changed?: boolean; // differs from what is saved: the label carries a marker
  children: React.ReactNode;
}) {
  const cls = ["form-row", top && "form-row-top", changed && "form-row-changed"]
    .filter(Boolean)
    .join(" ");
  return (
    <div className={cls}>
      <div className="form-label">
        {htmlFor ? <label htmlFor={htmlFor}>{label}</label> : <span>{label}</span>}
        {info && <InfoTip label={label}>{info}</InfoTip>}
      </div>
      <div className="form-control">{children}</div>
    </div>
  );
}

// SaveBar is pinned to the bottom of the window while the page has unsaved
// changes, so Save and Discard are in reach wherever the page is scrolled.
export function SaveBar({
  count,
  problems,
  error,
  saving,
  onSave,
  onDiscard,
}: {
  count: number;
  problems: string[];
  error: string;
  saving: boolean;
  onSave: () => void;
  onDiscard: () => void;
}) {
  if (count === 0 && !error) return null;
  return (
    <div className="save-bar" role="region" aria-label="Unsaved changes">
      <span className="save-bar-status">
        {error ? (
          <span className="error-text">{error}</span>
        ) : problems.length > 0 ? (
          <span className="error-text">{problems[0]}</span>
        ) : (
          `${count} unsaved ${count === 1 ? "change" : "changes"}`
        )}
      </span>
      <button type="button" onClick={onDiscard} disabled={saving}>
        Discard
      </button>
      <button
        type="button"
        className="primary"
        onClick={onSave}
        disabled={saving || count === 0 || problems.length > 0}
      >
        {saving ? "Saving…" : "Save"}
      </button>
    </div>
  );
}

// ColumnsEditor edits an ordered list of table columns: reorder, remove,
// add, or reset to the type's default. Controlled; the page saves it.
export function ColumnsEditor({
  type,
  value,
  onChange,
}: {
  type: string;
  value: string[];
  onChange: (columns: string[]) => void;
}) {
  const unselected = availableColumns(type).filter((k) => !value.includes(k));
  const move = (i: number, dir: -1 | 1) => {
    const j = i + dir;
    if (j < 0 || j >= value.length) return;
    const next = [...value];
    [next[i], next[j]] = [next[j], next[i]];
    onChange(next);
  };
  return (
    <div className="stack">
      <ol className="column-list">
        {value.map((k, i) => (
          <li key={k}>
            <span className="col-label">{COLUMN_DEFS[k]?.label ?? k}</span>
            <span className="col-actions">
              <button type="button" disabled={i === 0} onClick={() => move(i, -1)} aria-label="Move up">
                ↑
              </button>
              <button
                type="button"
                disabled={i === value.length - 1}
                onClick={() => move(i, 1)}
                aria-label="Move down"
              >
                ↓
              </button>
              <button
                type="button"
                onClick={() => onChange(value.filter((x) => x !== k))}
                aria-label="Remove"
              >
                ✕
              </button>
            </span>
          </li>
        ))}
      </ol>
      <div className="inline-controls">
        <select
          value=""
          aria-label="Add column"
          disabled={unselected.length === 0}
          onChange={(e) => {
            if (e.target.value) onChange([...value, e.target.value]);
          }}
        >
          <option value="">Add column…</option>
          {unselected.map((k) => (
            <option key={k} value={k}>
              {COLUMN_DEFS[k]?.label ?? k}
            </option>
          ))}
        </select>
        <button type="button" onClick={() => onChange(defaultColumns(type))}>
          Reset to default
        </button>
      </div>
    </div>
  );
}
