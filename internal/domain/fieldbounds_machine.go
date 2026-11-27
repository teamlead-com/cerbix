package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/alerttext"
)

// FR-046 / NFR-039 (func-field-bounds.md §3 D1, D2, D4, D5): the bounds of the three fields a
// MACHINE writes — a check message, an Alertmanager key and an OIDC subject. None of them is
// refused with a sentence: the message is cut, the key is replaced by its hash, and a first
// sign-in whose subject cannot be stored is refused as a sign-in.
const (
	// CheckMessageMax is the longest check message stored with a heartbeat, in code points (D1). A
	// longer one is cut with alerttext.Cut where it is stored and where an automatic incident's
	// opening body is built from it (D2).
	CheckMessageMax = 2000

	// OIDCSubjectMaxBytes is the longest OIDC subject, in BYTES, a NEW user is created under (D1,
	// D5): what OpenID Connect allows a subject. A user already stored under a longer one keeps
	// signing in.
	OIDCSubjectMaxBytes = 255

	// AlertmanagerKeyRawMax is the longest Alertmanager key, in code points, stored as it is (D4).
	// A longer key — or one that begins with AlertmanagerKeyHashPrefix — is stored as its hash.
	AlertmanagerKeyRawMax = 200

	// AlertmanagerKeyHashPrefix begins every hashed Alertmanager key: "sha256:" and 64 lower-case
	// hexadecimal digits.
	AlertmanagerKeyHashPrefix = "sha256:"
)

// CutCheckMessage is the check message as it is stored and as an automatic incident quotes it: a
// message of at most CheckMessageMax code points unchanged, a longer one cut by alerttext.Cut.
func CutCheckMessage(msg string) string {
	return alerttext.Cut(msg, CheckMessageMax)
}

// AlertmanagerKeys returns the form an Alertmanager key (the alert's fingerprint, else its
// alertname) is stored under, and the second form an incident opened before FR-046 may be stored
// under (D4):
//
//   - a key of more than AlertmanagerKeyRawMax code points is stored as
//     "sha256:" + hex(SHA-256(key)); its raw form is the second candidate of the lookup, since an
//     incident opened before the change kept the raw key;
//   - a key that begins with "sha256:" is stored as its hash too, so no short key can spell the hash
//     of a long one; a short one has no second form;
//   - any other key is stored as it is and has no second form.
//
// legacy is "" when the key has no second form.
func AlertmanagerKeys(key string) (stored, legacy string) {
	long := utf8.RuneCountInString(key) > AlertmanagerKeyRawMax
	if !long && !strings.HasPrefix(key, AlertmanagerKeyHashPrefix) {
		return key, ""
	}
	sum := sha256.Sum256([]byte(key))
	stored = AlertmanagerKeyHashPrefix + hex.EncodeToString(sum[:])
	if long {
		legacy = key
	}
	return stored, legacy
}

// OIDCSubjectStorable reports whether a NEW user may be created under sub (D5).
func OIDCSubjectStorable(sub string) bool {
	return len(sub) <= OIDCSubjectMaxBytes
}
