package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"unicode/utf8"
)

func fbmSHA(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// TestFR046AlertmanagerKeys pins D4's forms: the key stored, and the second form of the lookup.
func TestFR046AlertmanagerKeys(t *testing.T) {
	k200 := strings.Repeat("😀", 200) // 200 characters, 800 bytes: counted in characters
	k201 := k200 + "a"
	shortHash := fbmSHA("anything")
	longHash := AlertmanagerKeyHashPrefix + strings.Repeat("0", 300)
	cases := []struct {
		name, key, stored, legacy string
	}{
		{"short", "HighCPU", "HighCPU", ""},
		{"empty", "", "", ""},
		{"200 characters", k200, k200, ""},
		{"201 characters", k201, fbmSHA(k201), k201},
		{"short sha256: prefix", shortHash, fbmSHA(shortHash), ""},
		{"bare prefix", "sha256:", fbmSHA("sha256:"), ""},
		{"long sha256: prefix", longHash, fbmSHA(longHash), longHash},
		{"upper-case prefix is not the prefix", "SHA256:abc", "SHA256:abc", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stored, legacy := AlertmanagerKeys(c.key)
			if stored != c.stored || legacy != c.legacy {
				t.Fatalf("AlertmanagerKeys(%d chars) = (%q, %d chars), want (%q, %d chars)",
					utf8.RuneCountInString(c.key), stored, len(legacy), c.stored, len(c.legacy))
			}
		})
	}
	// A hashed key is "sha256:" and 64 lower-case hexadecimal digits.
	stored, _ := AlertmanagerKeys(k201)
	if len(stored) != len("sha256:")+64 || strings.ToLower(stored) != stored {
		t.Fatalf("hashed key %q", stored)
	}
}

// TestFR046CutCheckMessage pins D2's cut of the check message.
func TestFR046CutCheckMessage(t *testing.T) {
	exact := " " + strings.Repeat("ж", CheckMessageMax-2) + " "
	if got := CutCheckMessage(exact); got != exact {
		t.Fatal("a message of exactly CheckMessageMax characters changed")
	}
	long := strings.Repeat("😀", CheckMessageMax+1)
	got := CutCheckMessage(long)
	if utf8.RuneCountInString(got) != CheckMessageMax || !strings.HasSuffix(got, "…") ||
		got != strings.Repeat("😀", CheckMessageMax-1)+"…" {
		t.Fatalf("cut message has %d characters", utf8.RuneCountInString(got))
	}
	if CutCheckMessage("") != "" {
		t.Fatal("an empty message changed")
	}
}

// TestFR046OIDCSubjectStorable pins D5's bound: counted in bytes.
func TestFR046OIDCSubjectStorable(t *testing.T) {
	s255 := strings.Repeat("語", 85) // 255 bytes, 85 characters
	if !OIDCSubjectStorable(s255) || OIDCSubjectStorable(s255+"a") {
		t.Fatal("the subject bound is not 255 bytes")
	}
}
