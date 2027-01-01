// A password input with an eye button that reveals what was typed, so a new
// password can be double-checked instead of typed twice. Every password box in
// the dashboard uses it, so they all behave the same. Inline SVG, like the rest
// of the app's icons: there is no icon dependency.
import { useState } from "react";

type Props = Omit<React.InputHTMLAttributes<HTMLInputElement>, "type">;

export function PasswordField({ className, ...input }: Props) {
  const [shown, setShown] = useState(false);
  const label = shown ? "Hide password" : "Show password";
  return (
    <span className="pw-field">
      <input
        {...input}
        className={className}
        type={shown ? "text" : "password"}
        // The reveal state is per field and never remembered; the value is
        // masked again whenever the form is shown fresh.
        spellCheck={false}
        autoCapitalize="none"
        autoCorrect="off"
      />
      <button
        type="button"
        className="pw-toggle"
        aria-label={label}
        aria-pressed={shown}
        title={label}
        // Keep focus (and the caret) in the input when the eye is clicked.
        onMouseDown={(e) => e.preventDefault()}
        onClick={() => setShown((s) => !s)}
      >
        <EyeIcon off={shown} />
      </button>
    </span>
  );
}

// EyeIcon is an eye, struck through when `off`.
export function EyeIcon({ off }: { off: boolean }) {
  return (
    <svg
      viewBox="0 0 24 24"
      width="16"
      height="16"
      fill="none"
      stroke="currentColor"
      strokeWidth="2"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d="M1 12s4-7 11-7 11 7 11 7-4 7-11 7S1 12 1 12z" />
      <circle cx="12" cy="12" r="3" />
      {off && <line x1="3" y1="3" x2="21" y2="21" />}
    </svg>
  );
}
