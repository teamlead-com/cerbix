package api

// FR-046 I7, D6 (docs/specs/func-field-bounds.md): the safety net. A statement that fails because an
// index entry does not fit, in a handler FR-046 does not list, answers `400 {"error":"a value is too
// long"}` through serverError and through writeServiceError, and is logged at error level with its
// operation — with the constraint's name for an entry of about 3,500 bytes, without for one over
// 8,191 — and never with the value. Another 54000 stays a 500. The case is recognised by the code
// and PostgreSQL 16's routine names, so the same holds with the server's messages in another
// language; a later PostgreSQL that renames a routine fails this test.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func i7Random(n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, n)
	max := big.NewInt(int64(len(alphabet)))
	for i := range b {
		k, err := rand.Int(rand.Reader, max)
		if err != nil {
			panic(err)
		}
		b[i] = alphabet[k.Int64()]
	}
	return string(b)
}

// i7DB is a database of its own (created from CERBIX_TEST_DATABASE_DSN, dropped at cleanup) holding
// one private table with an index on its text column.
func i7DB(t *testing.T) (context.Context, string) {
	t.Helper()
	gate := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if gate == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the FR-046 safety-net test")
	}
	u, err := url.Parse(gate)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	admin, err := pgx.Connect(ctx, gate)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	// Registered before the stops below (D-0294), and before the drop's Cleanup, which runs first.
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	name := fmt.Sprintf("cerbix_test_api_fr046_i7_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		dctx, dcancel := context.WithTimeout(context.Background(), time.Minute)
		defer dcancel()
		if _, err := admin.Exec(dctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`); err != nil {
			t.Errorf("drop database: %v", err)
		}
	})
	u.Path = "/" + name
	dsn := u.String()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `CREATE TABLE fr046_notes (id bigserial PRIMARY KEY, note text NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `CREATE INDEX fr046_notes_note_idx ON fr046_notes (note)`); err != nil {
		t.Fatal(err)
	}
	return ctx, dsn
}

type i7Logs struct{ buf bytes.Buffer }

func (l *i7Logs) records(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(l.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

// TestFR046IndexEntryTooLargeIsA400 is I7, in whichever storage mode the database is.
func TestFR046IndexEntryTooLargeIsA400(t *testing.T) {
	ctx, dsn := i7DB(t)
	mid, huge := i7Random(3500), i7Random(9000)

	type answer struct {
		code    int
		body    string
		routine string
	}
	// run executes stmt on a fresh connection (after setup, e.g. a session language) inside a test
	// handler that answers through the function named, and returns the answer, the routine of the
	// PostgreSQL error, and the log records written.
	run := func(t *testing.T, through, setup, stmt string, args ...any) (answer, []map[string]any) {
		t.Helper()
		logs := &i7Logs{}
		h := New(nil, slog.New(slog.NewJSONHandler(&logs.buf, nil)), 8)
		var routine string
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := pgx.Connect(ctx, dsn)
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			defer conn.Close(ctx)
			if setup != "" {
				if _, err := conn.Exec(ctx, setup); err != nil {
					t.Fatalf("setup %q: %v", setup, err)
				}
			}
			_, err = conn.Exec(r.Context(), stmt, args...)
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) {
				routine = pgErr.Routine
			}
			if err == nil {
				t.Fatalf("%q did not fail", stmt)
			}
			wrapped := fmt.Errorf("store: write note: %w", err)
			switch through {
			case "serverError":
				h.serverError(w, "fr046_write_note", wrapped)
			case "writeServiceError":
				h.writeServiceError(w, "fr046_write_note", wrapped)
			}
		})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/fr046", nil))
		return answer{rec.Code, strings.TrimSpace(rec.Body.String()), routine}, logs.records(t)
	}

	insert := `INSERT INTO fr046_notes (note) VALUES ($1)`
	// Another 54000: an array larger than the server allows.
	other := `SELECT array_fill(0, ARRAY[200000000])`

	for _, lang := range []struct{ name, setup string }{{"server language", ""}, {"another language", "lc_messages"}} {
		t.Run(lang.name, func(t *testing.T) {
			setup := ""
			if lang.setup != "" {
				setup = i7OtherLanguage(t, ctx, dsn)
			}
			for _, through := range []string{"serverError", "writeServiceError"} {
				for _, c := range []struct {
					name, value, routine, constraint string
				}{
					{"about 3,500 bytes", mid, "_bt_check_third_page", "fr046_notes_note_idx"},
					{"over 8,191 bytes", huge, "index_form_tuple_context", ""},
				} {
					label := through + ", " + c.name
					got, recs := run(t, through, setup, insert, c.value)
					if got.routine != c.routine {
						t.Errorf("%s: PostgreSQL raised it in %q, the net names %q (a renamed routine?)", label, got.routine, c.routine)
					}
					if got.code != http.StatusBadRequest || got.body != `{"error":"a value is too long"}` {
						t.Errorf("%s = %d %s, want 400 a value is too long", label, got.code, got.body)
					}
					if len(recs) != 1 {
						t.Fatalf("%s: %d log records, want one", label, len(recs))
					}
					r := recs[0]
					if r["level"] != "ERROR" || r["msg"] != "api_value_too_long" || r["op"] != "fr046_write_note" {
						t.Errorf("%s: log record %v, want an error naming the operation", label, r)
					}
					if c.constraint != "" && r["constraint"] != c.constraint {
						t.Errorf("%s: constraint %v, want %q", label, r["constraint"], c.constraint)
					}
					if _, has := r["constraint"]; c.constraint == "" && has {
						t.Errorf("%s: a constraint %v where PostgreSQL names none", label, r["constraint"])
					}
					raw, _ := json.Marshal(r)
					if strings.Contains(string(raw), c.value[:64]) || strings.Contains(string(raw), c.value[len(c.value)-64:]) {
						t.Errorf("%s: the log record holds the value", label)
					}
					t.Logf("%s: routine %s", label, got.routine)
				}
				got, recs := run(t, through, setup, other)
				if got.code != http.StatusInternalServerError || got.body != `{"error":"internal error"}` {
					t.Errorf("%s, another 54000 (routine %s) = %d %s, want 500", through, got.routine, got.code, got.body)
				}
				if len(recs) != 1 || recs[0]["msg"] != "api_error" {
					t.Errorf("%s, another 54000: log %v, want api_error", through, recs)
				}
			}
		})
	}
}

// i7OtherLanguage finds a message language the server has a translation for and answers the SET
// that selects it; the test is skipped when the image has none (its messages stay English).
func i7OtherLanguage(t *testing.T, ctx context.Context, dsn string) string {
	t.Helper()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var english string
	if _, err := conn.Exec(ctx, `SELECT array_fill(0, ARRAY[200000000])`); err != nil {
		english = err.Error()
	}
	for _, loc := range []string{"de_DE.UTF-8", "de_DE.utf8", "fr_FR.UTF-8", "fr_FR.utf8", "ru_RU.UTF-8", "es_ES.UTF-8", "ja_JP.UTF-8"} {
		set := `SET lc_messages = '` + loc + `'`
		if _, err := conn.Exec(ctx, set); err != nil {
			continue
		}
		if _, err := conn.Exec(ctx, `SELECT array_fill(0, ARRAY[200000000])`); err != nil && err.Error() != english {
			t.Logf("messages in %s: %v", loc, err)
			return set
		}
	}
	t.Skip("this PostgreSQL image has no translated messages (no locale or no NLS); the net never reads them")
	return ""
}
