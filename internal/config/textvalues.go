package config

import (
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// validateTextValues refuses, at startup, every string of the configuration that holds a NUL
// character or bytes that are not UTF-8 (iter-0230 round 2, D-0295). PostgreSQL stores neither in a
// text value (SQLSTATE 22021) nor reads either as a uuid (22P02), and the API answers those
// SQLSTATEs as a refused value of the REQUEST (400). A configuration value that reaches the database
// — the SMTP password a mail save keeps, the bootstrap admin's address, the OIDC issuer an identity
// is stored under — would then fail a request that carried no such value, and be answered as the
// client's fault. No configuration value can legitimately hold either: not a path, a URL, a DSN, a
// token, an address or a label. So every string is checked, by its YAML key, and a value added later
// is checked without touching this file.
//
// The error names the key and never the value: a password or a token would otherwise be printed in
// the startup failure.
func validateTextValues(c *Config) error {
	return walkTextValues(reflect.ValueOf(c).Elem(), "")
}

func walkTextValues(v reflect.Value, path string) error {
	switch v.Kind() {
	case reflect.String:
		return checkTextValue(path, v.String())
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return nil
		}
		return walkTextValues(v.Elem(), path)
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
			if name == "-" {
				continue
			}
			if name == "" {
				name = strings.ToLower(f.Name)
			}
			if err := walkTextValues(v.Field(i), joinKey(path, name)); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if err := walkTextValues(v.Index(i), path+"["+strconv.Itoa(i)+"]"); err != nil {
				return err
			}
		}
	case reflect.Map:
		keys := v.MapKeys()
		sort.Slice(keys, func(i, j int) bool { return fmt.Sprint(keys[i]) < fmt.Sprint(keys[j]) })
		for _, k := range keys {
			// A key is a value too (a provider's or a region's name); a bad one is named by its
			// map, never quoted.
			if k.Kind() == reflect.String {
				if err := checkTextValue(path+" (a key)", k.String()); err != nil {
					return err
				}
			}
			if err := walkTextValues(v.MapIndex(k), joinKey(path, fmt.Sprint(k))); err != nil {
				return err
			}
		}
	}
	return nil
}

func joinKey(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

func checkTextValue(path, s string) error {
	if strings.IndexByte(s, 0) >= 0 {
		return fmt.Errorf("%s must not contain a NUL character", path)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s must be valid UTF-8", path)
	}
	return nil
}
