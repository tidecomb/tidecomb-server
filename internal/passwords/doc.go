// Package passwords is the server's password policy: what a new password
// must satisfy, and the bcrypt cost it is hashed at (TC-0183, finding 11 of
// TC-0182).
//
// One admin-selectable policy, not a rules builder. Current guidance (NIST
// SP 800-63B) favours length and a check against common passwords over
// composition rules, so a policy is only a minimum length and a hash cost;
// every policy also rejects a common password, the username itself, and
// anything over 72 bytes. That last one is bcrypt's limit: it ignores bytes
// past 72, so a longer password is refused with a clear error rather than
// silently truncated, and is never pre-hashed to get around it (a pre-hash
// changes every stored hash's meaning and needs its own migration).
//
// Length is counted in characters (runes), the 72-byte cap in bytes, so a
// password in a non-Latin script meets the minimum at the same length and
// hits the cap sooner.
//
// The common list (common.txt) is SecLists' 10k-most-common passwords,
// MIT-licensed (see common-LICENSE), kept to entries of eight characters or
// more (shorter ones fail every policy's minimum anyway), lowercased and
// de-duplicated; matching is case-insensitive. It is embedded and loaded
// once, on first use.
//
// The policy in force is the stricter of the --password-policy flag (a
// floor a deployment file can rely on) and the admin's stored choice. This
// package only defines policies and checks; storing and resolving them is
// the server's.
//
// Costs (measured 2026-11-12 with htpasswd, which tracks Go's bcrypt to
// within about 10%): per check, cost 10/11/12 took 0.15/0.28/0.55 s on a
// Raspberry Pi 4B, the slowest machine expected to run this, and
// 85/111/220 ms on a modest laptop. Cost 13 (1.1 s on the Pi) was judged too
// slow to wait for, and too much CPU to hand anyone who can send logins.
package passwords
