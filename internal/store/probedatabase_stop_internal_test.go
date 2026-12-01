package store

import (
	"context"
	"fmt"
	"os"
	osexec "os/exec"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
)

// iter-0230 F21 (iter-0229 item 21, D-0295): probeDatabaseAt creates a throwaway database and used to
// drop it only in the closure it returns, so a stop between its CREATE DATABASE and its return — a
// migration that fails, say — left the database on the server for good. The stop is a failure of
// the test that suffers it, so it is provoked in a child process (this test binary, re-run on the
// one child test below), and this test checks the server afterwards.

const probeStopChildEnv = "CERBIX_PROBE_STOP_CHILD"

func TestProbeDatabaseAtDropsItsDatabaseOnAStop(t *testing.T) {
	dsn := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run store tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	st, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(st.Close)

	cmd := osexec.CommandContext(ctx, os.Args[0], "-test.run=^TestProbeDatabaseAtStopChild$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), probeStopChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "migrate to 1:") {
		t.Fatalf("the child did not stop inside probeDatabaseAt after its CREATE DATABASE (err %v):\n%s", err, out)
	}
	prefix := fmt.Sprintf("cerbix_test_stopprobe_%d_", cmd.ProcessState.Pid())
	rows, err := st.pool.Query(ctx, `SELECT datname FROM pg_database WHERE starts_with(datname, $1)`, prefix)
	if err != nil {
		t.Fatalf("list probe databases: %v", err)
	}
	defer rows.Close()
	var leaked []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		leaked = append(leaked, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, n := range leaked {
		t.Errorf("probeDatabaseAt left database %s on the server after a stop between its CREATE and its return", n)
		if _, err := st.pool.Exec(ctx, `DROP DATABASE IF EXISTS `+n+` WITH (FORCE)`); err != nil {
			t.Errorf("drop the leaked %s: %v", n, err)
		}
	}
}

// TestProbeDatabaseAtStopChild runs only as TestProbeDatabaseAtDropsItsDatabaseOnAStop's child. It
// makes the probe's migration fail right after the CREATE DATABASE — goose's version table in a
// schema that does not exist — so probeDatabaseAt stops the test with t.Fatalf there.
func TestProbeDatabaseAtStopChild(t *testing.T) {
	if os.Getenv(probeStopChildEnv) == "" {
		t.Skip("child of TestProbeDatabaseAtDropsItsDatabaseOnAStop")
	}
	dsn := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	st, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(st.Close)
	goose.SetTableName("cerbix_no_such_schema.goose_db_version")
	_, _, done := probeDatabaseAt(t, st, ctx, "stopprobe", 1)
	done()
	t.Fatal("probeDatabaseAt returned: the migration into a missing schema was expected to stop the test")
}
