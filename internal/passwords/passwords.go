package passwords

import (
	_ "embed"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"
)

// Policy names a password policy. The zero value is not a policy; Parse
// rejects it, and Stricter treats it as weaker than any.
type Policy string

const (
	Home     Policy = "home"     // the default: LAN only
	Standard Policy = "standard" // a shared household, a VPN
	Exposed  Policy = "exposed"  // reachable from the Internet
)

// Default is the policy a server has when neither the flag nor the admin
// has chosen one.
const Default = Home

// MaxBytes is bcrypt's input limit; longer passwords are refused.
const MaxBytes = 72

// All lists the policies weakest first, the order the dashboard offers them.
var All = []Policy{Home, Standard, Exposed}

// Parse accepts a policy name, ignoring case and surrounding space.
func Parse(s string) (Policy, error) {
	p := Policy(strings.ToLower(strings.TrimSpace(s)))
	if p.rank() == 0 {
		return "", fmt.Errorf("unknown password policy %q: want home, standard or exposed", s)
	}
	return p, nil
}

func (p Policy) rank() int {
	switch p {
	case Home:
		return 1
	case Standard:
		return 2
	case Exposed:
		return 3
	}
	return 0
}

// AtLeast reports whether p is as strict as q or stricter.
func (p Policy) AtLeast(q Policy) bool { return p.rank() >= q.rank() }

// Stricter returns the stricter of a and b; an invalid or empty value
// never wins over a valid one.
func Stricter(a, b Policy) Policy {
	if b.rank() > a.rank() {
		return b
	}
	return a
}

// MinLength is the fewest characters a new password may have.
func (p Policy) MinLength() int {
	switch p {
	case Standard:
		return 12
	case Exposed:
		return 14
	}
	return 8
}

// Cost is the bcrypt cost for a password hashed under p. Existing hashes
// are not touched by a policy change; the server re-hashes one at the new
// cost on that user's next successful login.
func (p Policy) Cost() int {
	switch p {
	case Standard:
		return 11
	case Exposed:
		return 12
	}
	return 10
}

// Check reports why pw cannot be set for username under p, or nil. The
// error's text is meant to be shown to the person choosing the password.
func Check(p Policy, username, pw string) error {
	if p.rank() == 0 {
		return fmt.Errorf("unknown password policy %q", string(p))
	}
	if n := utf8.RuneCountInString(pw); n < p.MinLength() {
		return fmt.Errorf("password must be at least %d characters", p.MinLength())
	}
	if len(pw) > MaxBytes {
		return fmt.Errorf("password must be at most %d bytes (%d plain letters or digits; fewer for accented or non-Latin characters)", MaxBytes, MaxBytes)
	}
	if username != "" && strings.EqualFold(pw, username) {
		return fmt.Errorf("password must not be the username")
	}
	if IsCommon(pw) {
		return fmt.Errorf("that password is on a list of commonly used passwords; choose another")
	}
	return nil
}

//go:embed common.txt
var commonRaw string

var common struct {
	once sync.Once
	set  map[string]struct{}
}

// IsCommon reports whether pw, ignoring case, is on the embedded list.
func IsCommon(pw string) bool {
	common.once.Do(func() {
		lines := strings.Split(commonRaw, "\n")
		common.set = make(map[string]struct{}, len(lines))
		for _, l := range lines {
			if l = strings.TrimSpace(l); l != "" {
				common.set[strings.ToLower(l)] = struct{}{}
			}
		}
	})
	_, ok := common.set[strings.ToLower(pw)]
	return ok
}
