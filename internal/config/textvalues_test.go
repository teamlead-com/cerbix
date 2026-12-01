package config

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// iter-0230 round 2 P3-2: a configuration value with a NUL character (or bytes that are not UTF-8)
// is refused at startup, named by its key and never quoted. The values below reach the database: a
// request that never carried them would otherwise fail on PostgreSQL's 22021 and be answered 400, as
// if the client had sent a bad value.
func TestValidateRefusesANULInTheValuesThatReachTheDatabase(t *testing.T) {
	const secret = "s3cret-value"
	for _, tc := range []struct {
		key string
		set func(c *Config, v string)
	}{
		// Kept by PUT /api/v1/settings/mail when the body omits the password, and stored with the
		// mail group in instance_settings (handlers_settings.go, settings.Service.SaveMail).
		{"mail.smtp_password", func(c *Config, v string) { c.Mail.SMTPPassword = v }},
		// The bootstrap admin's address, written to users.email (auth.EnsureBootstrapAdmin).
		{"security.admin_email", func(c *Config, v string) { c.Security.AdminEmail = v }},
		// The issuer a sign-in's identity is stored under (go-oidc verifies the token's iss equals
		// it): user_identities at the first OIDC or machine sign-in.
		{"oidc.issuer", func(c *Config, v string) { c.OIDC.Issuer = v }},
		// A listed machine client is the client id a machine user's name falls back to (users).
		{"oidc.machine_clients[0]", func(c *Config, v string) { c.OIDC.MachineClients = []string{v} }},
	} {
		for _, bad := range []struct{ name, value string }{
			{"NUL", "a\x00" + secret},
			{"not UTF-8", "a\xff" + secret},
		} {
			t.Run(tc.key+"/"+bad.name, func(t *testing.T) {
				c := defaults()
				tc.set(c, bad.value)
				err := c.Validate()
				if err == nil {
					t.Fatalf("Validate accepted %s with a %s value", tc.key, bad.name)
				}
				if !strings.HasPrefix(err.Error(), tc.key+" ") {
					t.Fatalf("Validate = %q, want an error naming %s first", err, tc.key)
				}
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("Validate quotes the value: %q", err)
				}
			})
		}
	}
}

// Every string of the configuration is checked, by its YAML key: each leaf of a fully populated
// configuration — every field, one element of every list, one entry of every map and its key — is
// set, one at a time, to a value with a NUL character and to one that is not UTF-8.
func TestValidateRefusesANULInEveryConfigText(t *testing.T) {
	base := defaults()
	populate(reflect.ValueOf(base).Elem())
	if err := validateTextValues(base); err != nil {
		t.Fatalf("the populated configuration is refused before any value is broken: %v", err)
	}
	leaves := textLeaves(reflect.TypeOf(*base), nil, "")
	if len(leaves) < 40 {
		t.Fatalf("found %d text values, want every one of the configuration's (is the walk broken?)", len(leaves))
	}
	for _, leaf := range leaves {
		for _, bad := range []string{"a\x00s3cret", "a\xffs3cret"} {
			c := defaults()
			populate(reflect.ValueOf(c).Elem())
			setLeaf(reflect.ValueOf(c).Elem(), leaf.steps, bad)
			err := c.Validate()
			if err == nil {
				t.Errorf("%s = %q accepted", leaf.key, bad)
				continue
			}
			if !strings.HasPrefix(err.Error(), leaf.key+" ") {
				t.Errorf("%s = %q: Validate = %q, want an error naming the key first", leaf.key, bad, err)
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("%s: Validate quotes the value: %q", leaf.key, err)
			}
		}
	}
}

// A NUL written in the file itself, as YAML's own escape, is refused by Parse (and so by Load).
func TestParseRefusesANULEscapeInAValue(t *testing.T) {
	_, err := Parse([]byte("mail:\n  smtp_password: \"before\\0s3cret\"\n"))
	if err == nil || !strings.HasPrefix(err.Error(), "mail.smtp_password ") || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("Parse = %v, want mail.smtp_password refused without its value", err)
	}
}

// step is one move from a value to a part of it: a struct field, a list element, a map entry's
// value, or a map entry's key.
type step struct {
	field int
	index int
	key   string
	kind  byte // 'f' field, 'i' index, 'v' map value, 'k' map key
}

type textLeaf struct {
	key   string
	steps []step
}

const leafMapKey = "entry"

// populate fills every nil pointer, empty list and empty map with one element, and every empty
// string with a clean value.
func populate(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		if v.String() == "" {
			v.SetString("value")
		}
	case reflect.Pointer:
		if v.IsNil() {
			v.Set(reflect.New(v.Type().Elem()))
		}
		populate(v.Elem())
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				populate(v.Field(i))
			}
		}
	case reflect.Slice:
		if v.Len() == 0 {
			v.Set(reflect.Append(v, reflect.New(v.Type().Elem()).Elem()))
		}
		for i := 0; i < v.Len(); i++ {
			populate(v.Index(i))
		}
	case reflect.Map:
		if v.IsNil() {
			v.Set(reflect.MakeMap(v.Type()))
		}
		if v.Len() == 0 {
			e := reflect.New(v.Type().Elem()).Elem()
			populate(e)
			v.SetMapIndex(reflect.ValueOf(leafMapKey).Convert(v.Type().Key()), e)
		}
	}
}

// textLeaves lists every string reachable from t, named as the configuration names it.
func textLeaves(t reflect.Type, at []step, key string) []textLeaf {
	next := func(s step) []step { return append(append([]step(nil), at...), s) }
	switch t.Kind() {
	case reflect.String:
		return []textLeaf{{key: key, steps: at}}
	case reflect.Pointer:
		return textLeaves(t.Elem(), at, key)
	case reflect.Struct:
		var out []textLeaf
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
			out = append(out, textLeaves(f.Type, next(step{kind: 'f', field: i}), joinKey(key, name))...)
		}
		return out
	case reflect.Slice:
		return textLeaves(t.Elem(), next(step{kind: 'i', index: 0}), key+"["+strconv.Itoa(0)+"]")
	case reflect.Map:
		var out []textLeaf
		if t.Key().Kind() == reflect.String {
			out = append(out, textLeaf{key: key + " (a key)", steps: next(step{kind: 'k', key: leafMapKey})})
		}
		return append(out, textLeaves(t.Elem(), next(step{kind: 'v', key: leafMapKey}), joinKey(key, leafMapKey))...)
	}
	return nil
}

// setLeaf sets the string the steps lead to; a map entry is copied out, changed and put back (and a
// key is replaced by the broken one).
func setLeaf(v reflect.Value, steps []step, s string) {
	if len(steps) == 0 {
		v.SetString(s)
		return
	}
	if v.Kind() == reflect.Pointer {
		setLeaf(v.Elem(), steps, s)
		return
	}
	st, rest := steps[0], steps[1:]
	switch st.kind {
	case 'f':
		setLeaf(v.Field(st.field), rest, s)
	case 'i':
		setLeaf(v.Index(st.index), rest, s)
	case 'v':
		k := reflect.ValueOf(st.key).Convert(v.Type().Key())
		e := reflect.New(v.Type().Elem()).Elem()
		e.Set(v.MapIndex(k))
		setLeaf(e, rest, s)
		v.SetMapIndex(k, e)
	case 'k':
		k := reflect.ValueOf(st.key).Convert(v.Type().Key())
		e := v.MapIndex(k)
		v.SetMapIndex(k, reflect.Value{})
		v.SetMapIndex(reflect.ValueOf(s).Convert(v.Type().Key()), e)
	}
}
