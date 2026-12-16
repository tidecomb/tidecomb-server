// Admin page (user accounts + per-library roles) and the topbar
// account menu. Libraries themselves (paths, types, scanning) are managed
// on the Settings > Libraries section, not here.
import { useEffect, useRef, useState } from "react";
import { api, DeviceTokenRow, Library, SessionInfo, SessionRow, User } from "./api";
import { GlobeIcon } from "./components";
import { languageOptionLabel, useInterfaceLanguages } from "./languages";
import { PasswordField } from "./passwordfield";

const ROLES = ["", "viewer", "admin"] as const;

interface Draft {
  id?: string; // absent = create
  username: string;
  password: string;
  admin: boolean;
  roles: Record<string, string>;
  language: string; // "" = Auto
}

// UserLanguageSelect picks an account's interface language: Auto (the
// browser's language when the interface is translated into it, else the
// server's) or one language, each named in itself so it can be found by
// someone who cannot read the current one (TC-0220).
export function UserLanguageSelect({
  value,
  disabled,
  onChange,
}: {
  value: string;
  disabled?: boolean;
  onChange: (language: string) => void;
}) {
  const languages = useInterfaceLanguages();
  // Until the list loads, the current value stays shown (an option of its
  // own) so the select never displays a language the account does not have.
  const shown = languages ?? (value ? [value] : []);
  return (
    <select
      value={value}
      disabled={disabled || languages === undefined}
      onChange={(e) => onChange(e.target.value)}
    >
      <option value="">Auto (browser language)</option>
      {shown.map((code) => (
        <option key={code} value={code} lang={code}>
          {languageOptionLabel(code)}
        </option>
      ))}
    </select>
  );
}

// usePasswordMinLength is the server's current password minimum (its
// password policy), for the hint on a form that sets a password. 8 until it
// loads, or if the settings cannot be read: the server checks anyway, and
// says why in its error.
export function usePasswordMinLength(): number {
  const [min, setMin] = useState(8);
  useEffect(() => {
    let live = true;
    api
      .settings()
      .then((s) => live && s.password_min_length && setMin(s.password_min_length))
      .catch(() => {});
    return () => {
      live = false;
    };
  }, []);
  return min;
}

function emptyDraft(): Draft {
  return { username: "", password: "", admin: false, roles: {}, language: "" };
}

function UserForm({
  draft,
  libs,
  isFirstUser,
  onDone,
  onFirstAccount,
}: {
  draft: Draft;
  libs: Library[];
  isFirstUser: boolean;
  onDone: (saved: boolean) => void;
  onFirstAccount: (username: string) => void;
}) {
  // The first account created has no one else to grant it admin later —
  // there is no other signed-in admin left to do it, and creating this
  // account is also the moment open/anonymous access (which was standing
  // in for a global admin) switches off for good. Forcing it here removes
  // that lockout at the source instead of just warning about it.
  const [d, setD] = useState(isFirstUser ? { ...draft, admin: true } : draft);
  const minLength = usePasswordMinLength();
  const [error, setError] = useState("");
  const editing = d.id !== undefined;

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    try {
      if (editing) {
        await api.updateUser(d.id!, {
          admin: d.admin,
          roles: d.roles,
          language: d.language,
          ...(d.password ? { password: d.password } : {}),
        });
      } else {
        await api.createUser({
          username: d.username,
          password: d.password,
          admin: d.admin,
          roles: d.roles,
          language: d.language,
        });
        // Creating the first account ends anonymous access, and with it the
        // session this page is running in. If the server no longer accepts
        // it, hand over to the sign-in page rather than reloading a list
        // that can no longer be fetched.
        if (isFirstUser) {
          const still = await api.session().catch(() => null);
          if (!still) {
            onFirstAccount(d.username);
            return;
          }
        }
      }
      onDone(true);
    } catch (err) {
      setError(String((err as Error).message ?? err));
    }
  };

  return (
    <form className="user-form" onSubmit={submit}>
      <h3>{editing ? `Edit ${d.username}` : "New user"}</h3>
      <div className="fields">
        {!editing && (
          <label>
            Username
            <input
              value={d.username}
              autoFocus
              autoCapitalize="none"
              onChange={(e) => setD({ ...d, username: e.target.value })}
            />
          </label>
        )}
        <label>
          Password
          <PasswordField
            placeholder={editing ? "leave blank to keep" : `min ${minLength} characters`}
            autoComplete="new-password"
            value={d.password}
            onChange={(e) => setD({ ...d, password: e.target.value })}
          />
        </label>
        <label>
          <span>
            <GlobeIcon />
            Language
          </span>
          <UserLanguageSelect
            value={d.language}
            onChange={(language) => setD({ ...d, language })}
          />
        </label>
        <label className="check">
          <input
            type="checkbox"
            checked={d.admin}
            disabled={isFirstUser}
            onChange={(e) => setD({ ...d, admin: e.target.checked })}
          />
          Administrator (manage users; full access to all libraries)
        </label>
        {isFirstUser && (
          <p className="hint">
            This is the first account, so it must be an admin — creating it
            switches off anonymous access for everyone, and this account is
            what replaces it.
          </p>
        )}
      </div>
      {!d.admin && (
        <div className="role-grid">
          <span className="hint">Library access</span>
          {libs.map((lib) => (
            <label key={lib.id}>
              {lib.name}
              <select
                value={d.roles[lib.id] ?? ""}
                onChange={(e) =>
                  setD({ ...d, roles: { ...d.roles, [lib.id]: e.target.value } })
                }
              >
                {ROLES.map((r) => (
                  <option key={r} value={r}>
                    {r === "" ? "no access" : r === "viewer" ? "read-only" : "admin"}
                  </option>
                ))}
              </select>
            </label>
          ))}
        </div>
      )}
      {error && <div className="error">{error}</div>}
      <div className="actions">
        <button className="primary" type="submit">
          {editing ? "Save" : "Create"}
        </button>
        <button type="button" onClick={() => onDone(false)}>
          Cancel
        </button>
      </div>
    </form>
  );
}

// when formats unix seconds. "never" is a real answer: an account that has
// not signed in, or a token minted and not yet used.
const when = (unix?: number) =>
  unix ? new Date(unix * 1000).toLocaleString() : "never";

// clientLabel names a signed-in client from its User-Agent. The apps send
// their HTTP library's, not a browser's.
function clientLabel(ua?: string): string {
  if (!ua) return "unknown";
  if (!ua.startsWith("Mozilla/")) {
    if (/okhttp|ExoPlayer|Dalvik/i.test(ua)) return "Android app";
    if (/CFNetwork|AppleCoreMedia/.test(ua)) return "Apple app";
    if (/^Roku/.test(ua)) return "Roku app";
    return ua.split(" ")[0];
  }
  const browser = /Edg\//.test(ua)
    ? "Edge"
    : /Firefox\/|FxiOS/.test(ua)
      ? "Firefox"
      : /Chrome\/|CriOS/.test(ua)
        ? "Chrome"
        : /Safari\//.test(ua)
          ? "Safari"
          : "Browser";
  const os = /iPhone/.test(ua)
    ? "iPhone"
    : /iPad/.test(ua)
      ? "iPad"
      : /Android/.test(ua)
        ? "Android"
        : /Mac OS X/.test(ua)
          ? "macOS"
          : /Windows/.test(ua)
            ? "Windows"
            : /Linux/.test(ua)
              ? "Linux"
              : "";
  return os ? `${browser} on ${os}` : browser;
}

function roleSummary(u: User, libs: Library[]): string {
  if (u.admin) return "all libraries";
  const parts = libs
    .filter((l) => u.roles[l.id])
    .map((l) => `${l.name}: ${u.roles[l.id] === "admin" ? "admin" : "read-only"}`);
  return parts.length ? parts.join(", ") : "no libraries";
}

export function AdminPage({
  libs,
  session,
  onSession,
  onFirstAccount,
}: {
  libs: Library[];
  session: SessionInfo;
  onSession: (s: SessionInfo) => void;
  onFirstAccount: (username: string) => void;
}) {
  const [users, setUsers] = useState<User[]>([]);
  const [draft, setDraft] = useState<Draft>();
  const [error, setError] = useState("");

  const reload = () =>
    api
      .users()
      .then((u) => {
        setUsers(u);
        setError("");
      })
      .catch((e) => setError(String(e.message ?? e)));
  useEffect(() => {
    reload();
  }, []);

  const remove = async (u: User) => {
    if (!window.confirm(`Delete user "${u.username}"? Their sessions end immediately.`))
      return;
    try {
      await api.deleteUser(u.id);
      reload();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    }
  };

  return (
    <div className="admin">
      <h2>Users &amp; access</h2>
      <p className="hint">
        Accounts sign in to the dashboard; each non-admin account gets
        read-only or admin access per library. Libraries and their paths are
        managed on the Libraries section.
      </p>
      {error && <div className="error">{error}</div>}
      <table className="files users">
        <thead>
          <tr>
            <th>Username</th>
            <th>Access</th>
            <th>Created</th>
            <th>Last sign-in</th>
            <th>Last seen</th>
            <th />
          </tr>
        </thead>
        <tbody>
          {users.map((u) => (
            <tr key={u.id}>
              <td>
                {u.username}
                {u.admin && <span className="badge">admin</span>}
                {u.username === session.username && (
                  <span className="badge you">you</span>
                )}
              </td>
              <td className="path-dim">{roleSummary(u, libs)}</td>
              <td className="path-dim">
                {new Date(u.created_at * 1000).toISOString().slice(0, 10)}
              </td>
              <td className="path-dim">{when(u.last_login)}</td>
              <td className="path-dim">{when(u.last_seen)}</td>
              <td className="row-actions">
                {u.username !== session.username && (
                  <button
                    title="See the dashboard as this user sees it"
                    onClick={() =>
                      api
                        .impersonate(u.id)
                        .then(onSession)
                        .catch((e) => setError(String((e as Error).message ?? e)))
                    }
                  >
                    View as
                  </button>
                )}
                <button
                  onClick={() =>
                    setDraft({
                      id: u.id,
                      username: u.username,
                      password: "",
                      admin: u.admin,
                      roles: { ...u.roles },
                      language: u.language ?? "",
                    })
                  }
                >
                  Edit
                </button>
                <button onClick={() => remove(u)}>Delete</button>
              </td>
            </tr>
          ))}
          {users.length === 0 && (
            <tr>
              <td colSpan={6} className="path-dim">
                No user accounts yet.
              </td>
            </tr>
          )}
        </tbody>
      </table>
      {draft ? (
        <UserForm
          draft={draft}
          libs={libs}
          isFirstUser={draft.id === undefined && users.length === 0}
          onFirstAccount={onFirstAccount}
          onDone={(saved) => {
            setDraft(undefined);
            if (saved) reload();
          }}
        />
      ) : (
        <button className="primary" onClick={() => setDraft(emptyDraft())}>
          Add user
        </button>
      )}
      <SessionsPanel />
      <DevicesPanel />
    </div>
  );
}

// SessionsPanel lists every signed-in browser and app, and signs one out.
function SessionsPanel() {
  const [rows, setRows] = useState<SessionRow[]>([]);
  const [error, setError] = useState("");

  const reload = () =>
    api
      .sessions()
      .then((r) => {
        setRows(r.sessions ?? []);
        setError("");
      })
      .catch((e) => setError(String(e.message ?? e)));

  useEffect(() => {
    reload();
  }, []);

  const signOut = async (s: SessionRow) => {
    const who = s.username || "the API token";
    if (!confirm(`Sign out ${clientLabel(s.user_agent)} (${who})?`)) return;
    try {
      await api.revokeSession(s.id);
    } catch (e) {
      setError(String((e as Error).message ?? e));
      return;
    }
    await reload();
  };

  if (rows.length === 0 && !error) return null;
  return (
    <>
      <h2 className="section-gap">Signed-in devices</h2>
      <p className="hint">
        Browsers and apps signed in to this server. A sign-in ends after a year
        without use (30 days, used or not, when made with the API token). Signing
        one out takes effect on its next request.
      </p>
      {error && <div className="error">{error}</div>}
      <table className="files users">
        <thead>
          <tr>
            <th>User</th>
            <th>Device</th>
            <th>Address</th>
            <th>Signed in</th>
            <th>Last seen</th>
            <th />
          </tr>
        </thead>
        <tbody>
          {rows.map((s) => (
            <tr key={s.id}>
              <td>{s.username || <span className="path-dim">API token</span>}</td>
              <td title={s.user_agent}>
                {clientLabel(s.user_agent)}
                {s.current && <span className="badge you">this one</span>}
              </td>
              <td className="path-dim">{s.ip}</td>
              <td className="path-dim">{when(s.created_at)}</td>
              <td className="path-dim">{when(s.last_seen)}</td>
              <td className="row-actions">
                {!s.current && <button onClick={() => signOut(s)}>Sign out</button>}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </>
  );
}

// API_TOKENS_HINT explains an API token wherever one is listed. The API and
// the code call them device tokens (POST /api/device-tokens); the dashboard
// says "API tokens" because no app creates one yet, so today they are keys
// for scripts. When the phone apps' background backup starts minting its
// own, each named for its phone, "Devices" may be the better name again.
export const API_TOKENS_HINT =
  "An upload-only key for a script or, later, the phone apps' background backup. " +
  "Each works for one library and cannot browse, stream, edit or delete. " +
  "Revoke one if it is lost.";

// DevicesPanel is the server owner's view of every device credential that
// can reach their libraries: who it belongs to, which library it may upload
// into, when it was last heard from, and a way to cut it off.
//
// It exists because the per-user panel on the Account page cannot answer
// the question an operator actually has. A device that needs revoking is
// usually one its owner has lost, and asking each user in turn what is on
// their phone is not an answer.
//
// Shown only once a token exists: with none, the section is a table
// explaining something nobody has set up.
function DevicesPanel() {
  const [rows, setRows] = useState<DeviceTokenRow[]>([]);
  const [error, setError] = useState("");

  const reload = () =>
    api
      .allDeviceTokens()
      .then((r) => {
        setRows(r.tokens ?? []);
        setError("");
      })
      .catch((e) => setError(String(e.message ?? e)));

  useEffect(() => {
    reload();
  }, []);

  const revoke = async (t: DeviceTokenRow) => {
    if (
      !confirm(
        `Revoke "${t.name || t.id}" belonging to ${t.username || "an unknown user"}? ` +
          `It stops working on its next request.`
      )
    )
      return;
    try {
      await api.deleteDeviceToken(t.id);
      await reload();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    }
  };

  if (rows.length === 0 && !error) return null;
  return (
    <>
      <h2 className="section-gap">
        API tokens <span className="badge experimental">Experimental</span>
      </h2>
      <p className="hint">
        {API_TOKENS_HINT} Revoking takes effect on the token&rsquo;s next request.
      </p>
      {error && <div className="error">{error}</div>}
      <table className="files users">
        <thead>
          <tr>
            <th>Name</th>
            <th>Owner</th>
            <th>Uploads into</th>
            <th>Last used</th>
            <th>Expires</th>
            <th />
          </tr>
        </thead>
        <tbody>
          {rows.map((t) => (
            <tr key={t.id}>
              <td>{t.name || <span className="path-dim">{t.id}</span>}</td>
              <td>{t.username || <span className="path-dim">(deleted user)</span>}</td>
              <td className="path-dim">{t.library}</td>
              <td className="path-dim">{when(t.last_used)}</td>
              <td className="path-dim">{when(t.expires_at)}</td>
              <td className="row-actions">
                <button onClick={() => revoke(t)}>Revoke</button>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </>
  );
}

// AccountMenu is the topbar hamburger dropdown: who am I, sign out, and a
// link into Settings. Changing the password now lives on the Settings
// Account section (ChangePasswordForm below).
export function AccountMenu({
  session,
  onSignedOut,
}: {
  session: SessionInfo;
  onSignedOut: () => void;
}) {
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (!open) return;
    const close = (e: MouseEvent) => {
      if (!ref.current?.contains(e.target as Node)) setOpen(false);
    };
    window.addEventListener("mousedown", close);
    return () => window.removeEventListener("mousedown", close);
  }, [open]);

  const signOut = async () => {
    await api.logout().catch(() => {});
    onSignedOut();
  };

  return (
    <div className="account" ref={ref}>
      <button
        className="hamburger"
        aria-label="Menu"
        aria-expanded={open}
        onClick={() => setOpen(!open)}
      >
        <svg width="20" height="20" viewBox="0 0 20 20" aria-hidden="true">
          <path
            d="M3 6h14M3 10h14M3 14h14"
            stroke="currentColor"
            strokeWidth="2"
            strokeLinecap="round"
          />
        </svg>
      </button>
      {open && (
        <div className="menu">
          <div className="menu-user">
            {session.username || "anonymous"}
            {session.impersonating && session.real_username && (
              <div className="menu-real">signed in as {session.real_username}</div>
            )}
          </div>
          <a onClick={signOut}>Sign out</a>
          <a href="#/settings" onClick={() => setOpen(false)}>
            Settings
          </a>
        </div>
      )}
    </div>
  );
}

// ChangePasswordForm is the self-service password change, shown on the
// Settings Account section. Only meaningful for a real (non-token) user
// who is not impersonating — the caller gates its visibility.
export function ChangePasswordForm() {
  const minLength = usePasswordMinLength();
  const [current, setCurrent] = useState("");
  const [next, setNext] = useState("");
  const [msg, setMsg] = useState("");

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    try {
      await api.changePassword(current, next);
      setMsg("Password changed");
      setCurrent("");
      setNext("");
    } catch (err) {
      setMsg(String((err as Error).message ?? err));
    }
  };

  return (
    <form className="pw-form" onSubmit={submit}>
      <PasswordField
        placeholder="Current password"
        autoComplete="current-password"
        value={current}
        onChange={(e) => setCurrent(e.target.value)}
      />
      <PasswordField
        placeholder={`New password (min ${minLength})`}
        autoComplete="new-password"
        value={next}
        onChange={(e) => setNext(e.target.value)}
      />
      <button className="primary" type="submit">
        Change password
      </button>
      {msg && <div className="hint">{msg}</div>}
    </form>
  );
}
