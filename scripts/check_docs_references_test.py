"""Fixture tests for the FR-024 stale-spelling guard in check-docs-references.py.

A guard that is not itself tested is a sentence about a guard. Each case below is a shape one review
round actually found, or the hole the guard's own first draft had.
"""
import ast
import contextlib
import glob
import io
import importlib.util
import os
import re
import pathlib
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
CHECKER = os.path.join(HERE, "check-docs-references.py")
spec = importlib.util.spec_from_file_location("cdr", CHECKER)
cdr = importlib.util.module_from_spec(spec)
spec.loader.exec_module(cdr)

SPEC = "docs/specs/func-reliability-gate.md"


def flagged(path, text):
    return [m for (_, _, _, m) in cdr.gate_stale_findings(path, text.split("\n"))]


class StaleSpellingGuard(unittest.TestCase):
    def test_prose_in_the_spec_is_flagged(self):
        self.assertTrue(flagged(SPEC, "within bounds; `max_seal_lag` is a duration in `1m..24h`."))

    def test_the_normative_schema_fence_is_scanned(self):
        text = "```\nservice_gate_policies (max_seal_lag int CHECK 300..86400)\n```"
        self.assertTrue(flagged(SPEC, text), "a retired spelling inside the schema fence must be flagged")

    def test_only_the_marked_fixture_fence_is_a_quotation(self):
        text = "```retired-spellings\nmax_seal_lag (not followed by _seconds)\n1m..24h\n```"
        self.assertEqual(flagged(SPEC, text), [])

    def test_the_new_spelling_is_not_flagged(self):
        self.assertEqual(flagged(SPEC, "`max_seal_lag_seconds` is an integer in `300..86400`."), [])

    def test_status_rows_for_the_requirement_are_scanned(self):
        row = "| FR-024 | the seal-lag bound (`max_seal_lag`, default 15m) | TODO | x |"
        self.assertTrue(flagged("docs/status.md", row))

    def test_other_status_rows_are_not(self):
        row = "| FR-021 | something mentioning max_seal_lag historically | DONE | x |"
        self.assertEqual(flagged("docs/status.md", row), [])

    def test_decision_sections_are_scoped_by_heading(self):
        late = ("## D-0199 — FR-024 revision 9: something\n\n"
                "the per-policy `max_seal_lag` stays the owner's authority.")
        self.assertTrue(flagged("docs/decisions.md", late), "a late FR-024 decision line must be flagged")
        other = ("## D-0150 — status projection\n\n"
                 "the old `max_seal_lag` idea from another feature.")
        self.assertEqual(flagged("docs/decisions.md", other), [])

    def test_a_supersession_note_may_quote(self):
        note = ("## D-0190 — FR-024 seal lag\n\n"
                "> This record originally said `max_seal_lag` and `1m..24h`.\n"
                "`max_seal_lag_seconds` (named `max_seal_lag` at the time, renamed in revision 4) is the field.")
        self.assertEqual(flagged("docs/decisions.md", note), [])

    def test_mentioning_a_revision_number_is_not_an_exemption(self):
        self.assertTrue(flagged(SPEC, "Revision 3 allowed `max_seal_lag` of one minute, which is wrong."))

    def test_revision_six_vocabulary_is_retired(self):
        # Round 6 P1-4: the guard passed while §7 still required the names §5a had dropped.
        for line in (
            "the purge runs in batches of `decision_purge_batch`",
            "`…_purge_backlog_rows` moves",
            "`…_oldest_eligible_seconds` moves",
            "one partition per calendar month",
            "lives in a monthly RANGE partition",
            "`fact_revision_ids[]` — the revisions",
        ):
            self.assertTrue(flagged(SPEC, line), line)
        self.assertEqual(flagged(SPEC, "`decision_purge_max_partitions`, `fact_revisions`, one partition per UTC day"), [])

    def test_revision_seven_vocabulary_is_retired(self):
        for line in (
            "because a decision id carries no time",
            "373 at the 365-day maximum",
            "the full list is recoverable from the retained",
            "with `CREATE TABLE IF NOT EXISTS … PARTITION OF`",
            "a row lives at most `retention + 1 day` and",
        ):
            self.assertTrue(flagged(SPEC, line), line)
        for line in (
            "readable until detach (`retention + <1 day + ≤ purge_every`)",
            "PARTITION BY RANGE (evaluated_at)",
            "`CREATE TABLE … PARTITION OF` takes `ACCESS EXCLUSIVE` on the parent, which is why it is not used",
            "up to `retention + lead + 1 = 396` of them",
        ):
            self.assertEqual(flagged(SPEC, line), [], line)

    def test_revision_eight_vocabulary_is_retired(self):
        for line in (
            "lifetime `retention + 1 day + decision_purge_every` under a healthy pass",
            "the read answers 500 `ledger_identity` and never picks one",
            "answers 404 without touching the database",
            "at most `lead + 1` cheap operations, unbudgeted, so",
            '`cerbix_gate_evaluate_errors_total{kind="partition_identity"}` counts it',
        ):
            self.assertTrue(flagged(SPEC, line), line)
        for line in (
            "`retention + <1 day + ≤ decision_purge_every` after `evaluated_at`",
            '`cerbix_gate_maintenance_errors_total{kind="partition_identity"}` and pages',
        ):
            self.assertEqual(flagged(SPEC, line), [], line)

    def test_revision_nine_vocabulary_is_retired(self):
        for line in (
            "the two indexes and fill factor sit outside",
            "INDEX (id), INDEX (project_id, evaluated_at DESC);",
            "`detached_at` is older than one `decision_purge_every` AND",
            "the D7 always-present fields plus `state`, `action`, `service_id`",
            "so creation costs at most `2 × 2 s × create_max` of the 30 s pass",
            "within the rate and concurrency bounds above",
        ):
            self.assertTrue(flagged(SPEC, line), line)
        for line in (
            "the four indexes per partition (§5: the PK, the local unique id, the two listing paths",
            "`CREATE UNIQUE INDEX (id)` + `COMMENT ON TABLE` — the LOCAL UNIQUE INDEX (id) is current vocabulary",
            "`detached_at <= now() − decision_purge_every` on the database clock",
            "evaluation under rate AND concurrency, ledger reads under concurrency only",
        ):
            self.assertEqual(flagged(SPEC, line), [], line)

    def test_revision_ten_vocabulary_is_retired(self):
        for line in (
            "the extra row's existence, not a count, produces `next_cursor`",
            "produces `next_cursor` from the `LIMIT + 1` row and `null`",
            "body {policy_revision, action, reason, expires_at}",
            "and the pool holds one connection fewer after a dead-connection release",
            "Each page is ONE index-range scan (review round 9 P1-3)",
            "Removal therefore begins no later than t = 12 s with budget for at least one",
            "reads as inert in `GET …/override` history",
        ):
            self.assertTrue(flagged(SPEC, line), line)
        for line in (
            "encodes the cursor from the last of THOSE — never from the extra row",
            "body {policy_revision, reason, expires_at}",
            "an Append or Merge Append with one scan per surviving child",
        ):
            self.assertEqual(flagged(SPEC, line), [], line)

    def test_revision_eleven_vocabulary_is_retired(self):
        for line in (
            "(`lock_timeout + statement_timeout`) fits before the deadline",
            "the six policy/override routes of D13a",
            "revoked_via_token (null until revoked)}",
            "one-active, seven-day regime keeps that small",
            "skips the pass. Each pass is bounded to `subCadenceTimeout`.",
            "each pass bounded to `subCadenceTimeout` |",
        ):
            self.assertTrue(flagged(SPEC, line), line)
        for line in (
            "`lock_timeout = min(2 s, statement_timeout)`",
            "the eight policy/override routes of D13a",
            "a pass's whole lifecycle (work ≤ 27 s + cleanup ≤ 3 s) fits `subCadenceTimeout`",
        ):
            self.assertEqual(flagged(SPEC, line), [], line)

    def test_revision_twelve_vocabulary_is_retired(self):
        for line in (
            "the revoker triple is non-null for `manual` and null for `expired`",
            "only a `manual` closure has a human revoker",
            "the same row reads the same status before and after that closure",
            "Concurrent inserts cannot duplicate or skip an item: a new row has a later `evaluated_at`",
        ):
            self.assertTrue(flagged(SPEC, line), line)
        for line in (
            "only a `manual` closure carries attribution",
            "a key returned once is never returned again",
        ):
            self.assertEqual(flagged(SPEC, line), [], line)

    def test_pre_approval_lifecycle_wording_is_retired(self):
        for line in (
            "Two gates remain before code: the review's focused confirmation of THIS revision, and",
            "## 6. Acceptance invariants (FR-024) — draft, numbered on acceptance",
        ):
            self.assertTrue(flagged(SPEC, line), line)
        self.assertTrue(flagged("docs/status.md", "| FR-024 | … Ahead of code: the review's focused confirmation and an approved UI mock. | TODO | x |"))
        self.assertEqual(flagged(SPEC, "## 6. Acceptance invariants (FR-024) — approved design contract, discharged on implementation"), [])

    def test_duplicate_schema_headers_are_caught(self):
        text = "service_gate_decisions  (a)\nservice_gate_overrides  (b)\nservice_gate_decisions  (c)\n"
        self.assertEqual(cdr.gate_duplicate_headers(text), ["service_gate_decisions"])


TABLE = """## H

| # | invariant | discharge |
| - | --------- | --------- |
| 1 | one | `TestOne` |
| 2 | two | `TestTwo` |
"""


class DischargeParsing(unittest.TestCase):
    """Review [49]/[50]: the parser wrote straight into a dict, so a SECOND row for the same number
    replaced the first and disappeared — a table could carry two rows for invariant 1, be one
    invariant short, and still satisfy both a count and a required-key check. The same loop only
    asked whether every required number was present, so an EXTRA row above the count was invisible
    too. Both are now returned, and these probes fail if either regresses."""

    def test_a_second_row_for_the_same_number_is_reported_not_overwritten(self):
        rows, dups = cdr.discharge_rows(TABLE + "| 1 | one again | `TestThree` |\n", "## H")
        self.assertEqual(dups, [1])
        self.assertEqual(rows[1], "`TestOne`")    # the FIRST row is kept, the duplicate is named
        self.assertEqual(sorted(rows), [1, 2])

    def test_a_clean_table_reports_no_duplicates(self):
        rows, dups = cdr.discharge_rows(TABLE, "## H")
        self.assertEqual(dups, [])
        self.assertEqual(sorted(rows), [1, 2])

    def test_a_missing_table_is_distinguishable_from_an_empty_one(self):
        rows, dups = cdr.discharge_rows(TABLE, "## NOT THERE")
        self.assertIsNone(rows)
        self.assertEqual(dups, [])

    def test_a_row_numbered_above_the_matrix_size_is_visible_to_the_caller(self):
        rows, _ = cdr.discharge_rows(TABLE + "| 10 | extra | `TestTen` |\n", "## H")
        # `check_discharge` compares this key set with range(1, count+1) EXACTLY; before review [50]
        # it only looked up the required keys, so this row rode along unnoticed.
        self.assertEqual(sorted(set(rows) - set(range(1, 3))), [10])


class TheCheckerClosesWhatItOpens(unittest.TestCase):
    """Review [54]: every call site read documents with a bare `open(...).read()`, leaking the
    descriptor until the collector noticed — 46 ResourceWarning lines from one verbose run, over the
    temporary fixtures and every scanned living document alike. They are all routed through `read()`
    now, and this asserts it structurally: an AST walk, not a grep, so the sentence describing the
    old habit in that function's own docstring cannot satisfy or trip the check."""

    def test_no_open_call_escapes_a_with_statement(self):
        tree = ast.parse(pathlib.Path(CHECKER).read_text(encoding="utf-8"))
        managed = set()
        for node in ast.walk(tree):
            if isinstance(node, ast.With):
                for item in node.items:
                    for sub in ast.walk(item.context_expr):
                        managed.add(id(sub))
        stray = [
            node.lineno
            for node in ast.walk(tree)
            if isinstance(node, ast.Call)
            and isinstance(node.func, ast.Name)
            and node.func.id == "open"
            and id(node) not in managed
        ]
        self.assertEqual(stray, [], f"open() outside a `with` at line(s) {stray} — use read()")


class DecisionsAreVocabularyGuarded(unittest.TestCase):
    """Review [49]: FR-025 §10 promises the retired spellings are refused in every LIVING document,
    and AGENTS lists docs/decisions.md among those edited in place — but it was in neither the
    scanned list nor, therefore, the guard. Reference checking stays off for it; the vocabulary
    guard does not."""

    def test_decisions_is_in_the_scanned_set_and_not_in_the_reference_checked_one(self):
        self.assertIn(cdr.DECISIONS_DOC, cdr.change_guard_docs())
        self.assertNotIn(cdr.DECISIONS_DOC, cdr.LIVING)  # not reference-checked, deliberately

    def test_a_retired_spelling_in_a_decisions_style_document_is_refused(self):
        """The functional probe, not a list membership: give the guard a file that says
        `change_events` and it must object. The first version of this test asserted on the
        function's docstring, which is a sentence that cannot fail."""
        with tempfile.TemporaryDirectory() as d:
            bad_doc = os.path.join(d, "decisions.md")
            with open(bad_doc, "w", encoding="utf-8") as fh:
                fh.write("## D-9999\n\nThe pipeline writes a row into `change_events` and sets `caused_by`.\n")
            found = cdr.check_change_stale_spellings([bad_doc])
            # BOTH retired spellings on that line are named, not just the first: a reader fixing one
            # and re-running should not discover the other on the next pass.
            self.assertEqual(len(found), 2, found)
            self.assertIn("service_changes", found[0][3])
            self.assertIn("preceded", found[1][3])

            good_doc = os.path.join(d, "clean.md")
            with open(good_doc, "w", encoding="utf-8") as fh:
                fh.write("## D-9999\n\nThe pipeline writes a row into `service_changes` and the note says preceded.\n")
            self.assertEqual(cdr.check_change_stale_spellings([good_doc]), [])

    def test_the_real_decisions_document_carries_no_retired_spelling(self):
        bad = [b for b in cdr.check_change_stale_spellings() if b[0] == cdr.DECISIONS_DOC]
        self.assertEqual(bad, [])



class ResolutionAndTestTokens(unittest.TestCase):
    """The two lookups that carried the checker's whole runtime (79 s → 0.3 s, 2026-09-03).

    Both were rewritten from a per-citation scan to a single indexed pass, and both have a shape
    that a speedup can silently break: the path index has to undo the `../` a doc writes because
    it cites relative to its OWN directory, and the test-name set has to keep answering the
    question the old substring test answered. The first of those broke in the first version of
    the rewrite and reported 352 healthy citations as missing.
    """

    def test_a_path_cited_relative_to_the_docs_directory_resolves(self):
        # `docs/status.md` cites the tree as `../internal/...`, which is the common case.
        self.assertTrue(cdr.resolves("../internal/store/monitors.go"))
        self.assertTrue(cdr.resolves("internal/store/monitors.go"))

    def test_a_path_cited_by_suffix_resolves(self):
        self.assertTrue(cdr.resolves("store/monitors.go"))

    def test_a_path_that_does_not_exist_does_not_resolve(self):
        self.assertFalse(cdr.resolves("internal/store/definitely_not_here.go"))
        self.assertFalse(cdr.resolves("../internal/store/definitely_not_here.go"))

    def test_a_declared_test_name_is_found(self):
        self.assertIn("TestScenarioBindingsRefusals", cdr.test_tokens(cdr.source_text()))

    def test_a_prefix_of_a_real_test_name_is_NOT_found(self):
        # The old check was `name in src`, a substring test, so a doc citing `TestScenarioBinding`
        # passed on the strength of `TestScenarioBindingsRefusals` existing. Verified against the
        # pre-rewrite implementation before this test was written: it passed there, and a citation
        # that only ever passed that way is exactly the stale evidence this checker exists to catch.
        self.assertNotIn("TestScenarioBinding", cdr.test_tokens(cdr.source_text()))


class EnumerationParsers(unittest.TestCase):
    """The parsers behind check_enumerations().

    Each is a regex over source it does not own. The failure that matters is not a wrong answer
    but an EMPTY one: a shape change upstream makes the pattern match nothing, and a guard that
    compares two empty sets passes while checking nothing. These pin the shapes.
    """

    def test_monitor_type_values_reads_constant_and_wire_value(self):
        src = '''const (
\tMonitorHTTP MonitorType = "http"
\tMonitorAsyncCanary MonitorType = "async_canary"
)'''
        self.assertEqual(cdr.monitor_type_values(src),
                         {"MonitorHTTP": "http", "MonitorAsyncCanary": "async_canary"})

    def test_monitor_type_values_finds_the_real_constants(self):
        vals = cdr.monitor_type_values()
        self.assertIn("http", vals.values())
        self.assertGreater(len(vals), 10, "an empty or tiny parse means the constant shape moved")

    def test_setnull_migrations_are_found_and_numbered(self):
        mig = cdr.setnull_migrations()
        self.assertTrue(mig, "no migration matched — the guard would compare nothing")
        self.assertTrue(all(m.isdigit() and len(m) == 5 for m in mig), mig)

    def test_mac_supported_types_are_wire_values_not_constants(self):
        types = cdr.mac_supported_types()
        self.assertTrue(types)
        self.assertIn("http", types)
        self.assertNotIn("MonitorHTTP", types)

    def test_mac_supported_types_returns_none_when_the_map_is_gone(self):
        self.assertIsNone(cdr.mac_supported_types("package fileprovider\n"))

    def test_flatten_joins_a_wrapped_go_comment(self):
        self.assertEqual(cdr.flatten("// six migrations use\n\t// the form (00070, 00093)"),
                         "// six migrations use the form (00070, 00093)")

    def test_the_repository_itself_satisfies_every_enumeration(self):
        self.assertEqual(cdr.check_enumerations(), [])


class SetNullSitesAreSelectedByContent(unittest.TestCase):
    """F3 — the ON DELETE SET NULL list is checked at EVERY site that states it.

    The guard matched one sentence, so it covered the project README and the code comment and missed
    the operator-facing refusal string beside that comment, which says the same thing in different
    words. That is how D5 drifted: the comment was corrected to six when 00093 arrived and the
    message stayed at five, so the person whose upgrade had just refused was handed the short list.

    These cases drive the FUNCTION over fixtures rather than over the tree, because the tree is
    correct now and a guard proven only against a correct tree is a guard nobody has seen fail.
    """

    def sites(self, text, mig, word, tmpname="README.md"):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, tmpname)
            pathlib.Path(path).write_text(text, encoding="utf-8")
            # `sites=` rather than a monkeypatched constant: the site set is DERIVED from the tree
            # now, and a fixture that replaced a hardcoded tuple was the reason the derivation was
            # never exercised (reviewer P2, party [334]).
            return [m for (_, _, _, m) in cdr.setnull_site_findings(mig, word, sites=[path])]

    MIG = ["00070", "00080", "00081", "00082", "00084", "00093"]

    # The DERIVATION itself, which no fixture reached while the site list was hardcoded and every
    # fixture replaced it (reviewer P2, party [334]). These assert the rule, not today's file names.

    def test_the_site_set_is_derived_and_reaches_beyond_the_two_stating_files(self):
        sites = cdr.setnull_sites()
        self.assertIn("README.md", sites)
        self.assertIn("internal/store/migrate.go", sites)
        self.assertGreater(len(sites), 2,
                           "a set of exactly the two hardcoded files is the hole this closed")
        for path in sites:
            self.assertTrue(cdr.SETNULL_PHRASE_RE.search(cdr.flatten(cdr.read(path, errors="ignore"))),
                            f"{path} is in the set without stating anything about the column-list form")

    def test_records_of_the_past_are_out_of_scope_by_rule(self):
        sites = cdr.setnull_sites()
        self.assertFalse([p for p in sites if p.startswith("docs/iterations/")],
                         "a closed report is immutable; its count was true when written")
        self.assertNotIn("CHANGELOG.md", sites,
                         "a released entry is a dated record, not a claim about today's schema")

    def test_the_derivation_finds_a_drifted_file_the_old_pair_never_named(self):
        """END TO END over a synthetic tree, which is what the previous fixtures could not do.

        They passed `sites=[one file]`, so the DERIVATION was never executed and a hardcoded pair
        would have satisfied every one of them. Here the tree is built, `setnull_sites` selects from
        it, and the drifted file is neither of the two the old list named.
        """
        with tempfile.TemporaryDirectory() as d:
            os.makedirs(os.path.join(d, "docs", "iterations"), exist_ok=True)
            os.makedirs(os.path.join(d, "internal", "store"), exist_ok=True)
            claim = ("six migrations use the column-list `ON DELETE SET NULL (col)` form "
                     "introduced in PostgreSQL 15.")
            stale = claim.replace("six", "five")
            pathlib.Path(d, "README.md").write_text(claim, encoding="utf-8")
            pathlib.Path(d, "internal", "store", "migrate.go").write_text("// " + claim, encoding="utf-8")
            pathlib.Path(d, "docs", "overview.md").write_text(stale, encoding="utf-8")
            pathlib.Path(d, "CHANGELOG.md").write_text(stale, encoding="utf-8")
            pathlib.Path(d, "docs", "iterations", "iter-0161.md").write_text(stale, encoding="utf-8")

            sites = cdr.setnull_sites(root=d)
            names = sorted(os.path.relpath(p, d) for p in sites)
            self.assertIn(os.path.join("docs", "overview.md"), names,
                          "a present-tense document outside the old pair must be selected")
            self.assertNotIn("CHANGELOG.md", names)
            self.assertNotIn(os.path.join("docs", "iterations", "iter-0161.md"), names)

            found = [m for (_, _, _, m) in cdr.setnull_site_findings(self.MIG, "six", sites=sites)]
            self.assertEqual(len(found), 1, found)
            self.assertIn('says "five migrations"', found[0])

    def test_the_default_site_set_is_the_derived_one(self):
        # The wiring, not the function: a caller that went back to a hardcoded pair would leave every
        # assertion above green. Read from the source, because there is nothing else to observe.
        src = pathlib.Path("scripts/check-docs-references.py").read_text(encoding="utf-8")
        body = src.split("def setnull_site_findings(", 1)[1].split("\ndef ", 1)[0]
        self.assertIn("setnull_sites() if sites is None else sites", body,
                      "the default must come from the derivation, not from a list written by hand")

    def test_the_plain_clause_is_a_different_subject(self):
        # `func-project-deletion.md` discusses plain ON DELETE SET NULL in 00007/00009. Reading it as
        # a claim about the PG15 column-list form reported a sentence that is entirely correct.
        text = "Incidents' `monitor_id` is likewise `SET NULL` (00009) but the incidents survive."
        # NOT named README.md: that file must keep stating the requirement, and a fixture standing in
        # for a spec has to be a file that may legitimately say nothing.
        self.assertEqual(self.sites(text, self.MIG, "six", tmpname="func-project-deletion.md"), [])

    def test_the_plain_clause_with_its_own_list_is_still_a_different_subject(self):
        # The version that KILLS a widened subject: plain `ON DELETE SET NULL` next to a real list of
        # two migrations. Read as a claim about the PG15 form it is a mismatch; read correctly it is
        # a sentence about a different feature and says nothing.
        text = "Rows are detached by plain ON DELETE SET NULL in migrations (00007, 00009)."
        self.assertEqual(self.sites(text, self.MIG, "six", tmpname="func-project-deletion.md"), [],
                         "the guard must not read the plain clause as the column-list requirement")

    def test_a_narrative_reference_to_one_migration_is_not_a_list(self):
        text = ("A production upgrade died on `00070`; six migrations use the column-list "
                "`ON DELETE SET NULL (col)` form.")
        self.assertEqual(self.sites(text, self.MIG, "six"), [])

    def test_a_stale_list_before_the_phrase_is_caught(self):
        # runbook.md writes the list BEFORE the phrase, which a forward-only window could not see.
        text = ("five migrations (`00070`, `00080`, `00081`, `00082`, `00084`) use the column-list "
                "`ON DELETE SET NULL (col)` form.")
        found = self.sites(text, self.MIG, "six")
        self.assertTrue(any("states the ON DELETE SET NULL migrations as" in m for m in found), found)
        self.assertTrue(any('says "five migrations"' in m for m in found), found)

    def test_a_count_without_the_verb_use_is_still_a_count(self):
        # overview.md says "in five migrations", and the first pattern required "migrations use".
        text = ("the schema uses the column-list `ON DELETE SET NULL (col)` form from PG15 in five "
                "migrations; `Migrate` refuses an older server.")
        found = self.sites(text, self.MIG, "six")
        self.assertTrue(any('says "five migrations"' in m for m in found), found)

    def test_a_list_in_the_refusal_wording_is_checked(self):
        # The exact phrasing the old guard could not see: no "N migrations use", no backticks.
        text = ('schema uses the column-list ON DELETE SET NULL form introduced in PostgreSQL 15 '
                '(migrations 00070, 00080, 00081, 00082, 00084). Nothing has been applied')
        self.assertTrue(self.sites(text, self.MIG, "six"))

    def test_a_correct_list_in_that_wording_passes(self):
        text = ('schema uses the column-list ON DELETE SET NULL form introduced in PostgreSQL 15 '
                '(migrations 00070, 00080, 00081, 00082, 00084, 00093). Nothing has been applied')
        self.assertEqual(self.sites(text, self.MIG, "six"), [])

    def test_a_wrong_count_in_the_comment_wording_is_still_checked(self):
        text = ("five migrations use PostgreSQL 15's column-list `ON DELETE SET NULL (col)` form "
                "(00070, 00080, 00081, 00082, 00084, 00093)")
        found = self.sites(text, self.MIG, "six")
        self.assertTrue(any("five migrations" in m for m in found), found)

    def test_a_site_that_stops_stating_it_is_a_finding(self):
        found = self.sites("nothing about migrations here", self.MIG, "six")
        self.assertTrue(any("no longer states" in m for m in found), found)

    def test_a_count_alone_is_enough_to_be_a_site(self):
        # The README states how many and not which; that must still be checked, and must not be
        # reported as a site that stopped stating it.
        text = "six migrations use the column-list `ON DELETE SET NULL (col)` form"
        self.assertEqual(self.sites(text, self.MIG, "six"), [])


class IterationCountGuardCoversTheWholeDirectory(unittest.TestCase):
    """F4 — the SET of iterations is derived from the directory, not enumerated call by call.

    It was one call per iteration, so the next report was unguarded until somebody remembered to
    add a line — and remembering is what this family of guards exists to stop depending on.

    Deriving it also showed the guard's early return was written for the two reports that carry a
    findings table: it complained about every report that does not, which is most of them and all
    of them immutable. A count with no rows to derive it from is now silence rather than an
    unanswerable complaint, and what remains is the subject: a count that disagrees with its rows.
    """

    def counts(self, table_rows, stated, name="iter-0999"):
        with tempfile.TemporaryDirectory() as d:
            report = os.path.join(d, f"{name}.md")
            rows = "".join(f"| {i} | a finding |\n" for i in range(1, table_rows + 1))
            pathlib.Path(report).write_text(f"# {name}\n\n{stated}\n\n{rows}", encoding="utf-8")
            return cdr.check_iteration_finding_counts(report, readers=())

    def test_a_count_that_matches_its_rows_passes(self):
        self.assertEqual(self.counts(3, "iter-0999 closed with three findings."), [])

    def test_a_count_that_disagrees_with_its_rows_is_reported(self):
        found = self.counts(3, "iter-0999 closed with four findings.")
        self.assertTrue(any("four findings" in m for m in found), found)

    def test_a_report_with_no_table_is_silent_rather_than_unanswerable(self):
        # Most historical reports have no numbered findings table, and they are immutable.
        self.assertEqual(self.counts(0, "iter-0999 closed with four findings."), [])

    def test_a_report_with_no_stated_count_is_silent(self):
        self.assertEqual(self.counts(3, "iter-0999 closed."), [])

    def test_every_iteration_report_in_the_tree_is_scanned_and_clean(self):
        reports = glob.glob("docs/iterations/iter-*.md")
        self.assertGreater(len(reports), 20, "the directory scan found almost nothing")
        found = []
        for r in sorted(reports):
            found += cdr.check_iteration_finding_counts(r)
        self.assertEqual(found, [])


class OpenapiRetentionAgreesWithTheDomain(unittest.TestCase):
    """E10 — the API reference's retention figure is the domain's default.

    It was hardcoded at fourteen days while the same file documented the bound as configurable, so
    an instance that had changed it read its own reference and was told the wrong number. A static
    schema cannot read a runtime value — deriving is not on offer, and saying it was would be a
    discharge nobody could perform — so the two are held EQUAL by a check that fails when they
    disagree.
    """

    def test_the_domain_default_is_parsed(self):
        self.assertEqual(cdr.expected_run_retention_default("DefaultExpectedRunRetentionDays = 21"), 21)

    def test_a_missing_constant_is_reported_rather_than_ignored(self):
        # A guard that answers None and then compares None to None passes while checking nothing.
        self.assertIsNone(cdr.expected_run_retention_default("package domain\n"))

    def test_the_repository_agrees(self):
        self.assertEqual(cdr.openapi_retention_findings(), [])


class GoCommentCitationsResolve(unittest.TestCase):
    """D6 — a `Test…` name cited in a Go COMMENT must resolve, like one cited in a document.

    The distinction that makes this guard work is `declared_test_names` rather than `test_tokens`:
    a comment is part of the source, so a token set collected over the source would let the comment
    satisfy itself. Two citations in the tree were dangling when this was written.
    """

    def test_declared_names_are_functions_and_not_mentions(self):
        names = cdr.declared_test_names()
        self.assertTrue(names, "no test functions found — the guard would flag everything")
        self.assertIn("TestTheAPINeverCallsASystemDoor", names)
        self.assertNotIn("TestAPIneverCallsASystemDoor", names,
                         "a name that only ever appeared in a comment must not count as declared")

    def test_the_tree_has_no_dangling_go_comment_citation(self):
        self.assertEqual([f"{p}:{n} {m}" for (p, n, _, m) in cdr.check_go_comment_citations()], [])

    # The BARE half, added after the backtick-only matcher was found to be the guard's own hole:
    # three unbackticked citations sat in the tree while it was green, one of them dangling, and one
    # of them added by the change that introduced the guard. Each rule below is a property of what a
    # citation IS, so each is pinned separately — a rule nobody can state is an exception wearing a
    # rule's clothes.

    def cited(self, line):
        """The guard's OWN decision for one line — called, not re-implemented.

        The first draft of these fixtures copied the rules instead of calling them, and so would
        have passed with the bare half deleted from the checker entirely.
        """
        return cdr.cited_test_names(line)

    def test_a_bare_citation_is_a_citation(self):
        self.assertEqual(self.cited("// see TestSomethingThatIsNotThere for the reason"),
                         {"TestSomethingThatIsNotThere"},
                         "the backtick was a house style, not the thing that makes a name a citation")

    def test_an_identifier_the_tree_declares_is_not_a_citation(self):
        self.assertIn("TestRunner", cdr.declared_go_identifiers(),
                      "internal/dispatch/amqp.go declares `type TestRunner`")
        self.assertEqual(self.cited("// TestRunner answers one test-RPC delivery."), set(),
                         "a package naming its own type is describing itself, not citing a test")

    def test_a_family_reference_is_not_a_citation_of_one_test(self):
        self.assertEqual(self.cited("// covered by TestGuardedDial* in this file"), set(),
                         "a prefix with a star names a family on purpose, and its members resolve")

    def test_a_name_the_sentence_marks_as_gone_is_not_a_citation(self):
        self.assertEqual(self.cited("// The former TestPreviewDegradesAtItsBudget was superseded"), set(),
                         "telling the reader it is gone is the opposite of sending them after it")
        self.assertEqual(self.cited("// see TestPreviewDegradesAtItsBudget"),
                         {"TestPreviewDegradesAtItsBudget"},
                         "the same name without the marker is an ordinary citation")

    def test_an_unrelated_marker_elsewhere_on_the_line_forgives_nothing(self):
        """Reviewer P2 on the first version of this rule.

        `HISTORICAL_RE` was read over the WHOLE line, so one `former` about something else forgave
        every bare citation beside it. The marker has to govern the NAME, which means the clause the
        name stands in — otherwise the guard answers a question about a different part of the
        sentence, and answers it in the direction of silence.
        """
        self.assertEqual(
            self.cited("// the former queue shape is gone; see TestSomethingMissing for the new one"),
            {"TestSomethingMissing"},
            "a marker in another clause is about another thing")
        self.assertEqual(
            self.cited("// no longer relevant. TestAlsoMissing explains the replacement"),
            {"TestAlsoMissing"},
            "a full stop ends the clause, and with it the marker's reach")

    def test_formerly_marks_the_name_as_gone(self):
        """iter-0231 §8 item 4: "Formerly TestRepairLockTimeoutKeepsTheFailurePath" was refused.

        `\\bformer\\b` does not match inside "Formerly", so the adverb was outside the vocabulary
        while the adjective was in it — the same statement about the same name, read two ways.
        """
        self.assertEqual(self.cited("// Formerly TestRepairLockTimeoutKeepsTheFailurePath"), set(),
                         "\"Formerly X\" tells the reader X is gone, exactly as \"the former X\" does")
        self.assertEqual(self.cited("// this was formerly TestGoneThree, now split in two"), set(),
                         "the lower-case adverb inside its clause is the same marker")
        self.assertEqual(self.cited("// formerly flaky. TestStillMissing covers the new path"),
                         {"TestStillMissing"},
                         "the new word obeys the clause rule like every other marker")

    def test_the_marker_reaches_its_own_clause_from_either_side(self):
        self.assertEqual(self.cited("// The former TestGoneOne was superseded in round 5"), set())
        self.assertEqual(self.cited("// TestGoneTwo is no longer in the tree"), set(),
                         "the marker may follow the name, as long as it is the same clause")

    def test_the_family_star_binds_to_its_own_occurrence(self):
        self.assertEqual(self.cited("// covered by TestGuardedDial* here"), set())
        self.assertEqual(self.cited("// TestFamilyOne* covers those; TestLonelyTwo does not exist"),
                         {"TestLonelyTwo"},
                         "a star on one name says nothing about a different bare name")

    def test_a_backticked_citation_is_never_forgiven_by_the_sentence(self):
        self.assertEqual(self.cited("// the former `TestGoneForGood` was superseded"),
                         {"TestGoneForGood"},
                         "the historical rule loosens the BARE half only; widening it to the "
                         "backticked half would let a real dangling citation hide behind a word")


class StoreDoorNamesResolve(unittest.TestCase):
    """iter-0232 round 5 item 20 — a store door a living document names must be declared in the tree.

    Four specs named `CreateIncidentBySystem` and `AddIncidentUpdateBySystem` for a round after both
    doors were removed: five citations no rule read, because neither is a path nor a `Test…` name.
    """

    def findings(self, text, declared=frozenset({"OpenAutoIncidentOfTransition", "insertMonitorTx"})):
        with tempfile.TemporaryDirectory() as d:
            doc = os.path.join(d, "spec.md")
            pathlib.Path(doc).write_text(text, encoding="utf-8")
            return [(n, m) for (_, n, _, m) in cdr.check_store_door_names([doc], set(declared))]

    def test_each_suffix_names_a_door(self):
        self.assertEqual(self.findings(
            "the reconciler through `CreateIncidentBySystem`\n"
            "the principal door AcknowledgeIncidentByPrincipal, bare\n"
            "and `ResolveAutoIncidentOfTrans` | `OpenGoneOfTransition` in a table\n"
            "the caller's transaction: `openServiceIncidentTx`\n"),
            [(1, "CreateIncidentBySystem"), (2, "AcknowledgeIncidentByPrincipal"), (3, "OpenGoneOfTransition"),
             (4, "openServiceIncidentTx")])

    def test_a_declared_door_a_test_and_a_marked_removal_pass(self):
        self.assertEqual(self.findings(
            "the reconciler through `OpenAutoIncidentOfTransition` and `insertMonitorTx`\n"
            "`TestIncidentEnqueuesOutboxInTx` is a test, held by the test-name rule\n"
            "`CreateIncidentBySystem` was removed in round 4\n"
            "a `pgx.Tx` and a store.Tx are not doors\n"), [])

    def test_the_tree_declares_the_doors_its_specs_name(self):
        declared = cdr.declared_go_names()
        for name in ("OpenAutoIncidentOfTransition", "ResolveAutoIncidentOfTransition", "OpenServiceIncidentTx",
                     "CreateIncidentByPrincipal", "closeServiceEpisodesTx"):
            self.assertIn(name, declared)
        self.assertNotIn("CreateIncidentBySystem", declared,
                         "a door planted in a test fixture's string is not a door of the tree")

    def test_the_living_documents_name_no_missing_door(self):
        self.assertEqual([f"{p}:{n} {m}" for (p, n, _, m) in cdr.check_store_door_names()], [])


class OpenapiRetentionGuardFails(unittest.TestCase):
    """E10, the half the first fixtures did not have (reviewer P2, party [325]).

    Those asserted a synthetic domain constant parses, that a missing one yields None, and that the
    repository currently agrees. Every one of them passes against a checker that returns `[]`
    unconditionally: they describe the TREE, not the guard. What discharges a guard is the case
    where it fails, so each way the two sources can disagree is pinned here by injection.
    """

    DOMAIN = "const DefaultExpectedRunRetentionDays = 14"

    def find(self, domain_src, doc):
        return cdr.openapi_retention_findings(domain_src=domain_src, openapi_doc=doc)

    def test_agreement_is_silent(self):
        doc = "described as the retention window, whose DEFAULT is 14 days, and no longer."
        self.assertEqual(self.find(self.DOMAIN, doc), [])

    def test_a_disagreeing_number_is_a_finding_that_names_both(self):
        doc = "described as the retention window, whose DEFAULT is 21 days, and no longer."
        found = self.find(self.DOMAIN, doc)
        self.assertEqual(len(found), 1, "the schema and the domain disagree and the guard was silent")
        self.assertIn("21", found[0][3])
        self.assertIn("14", found[0][3], "a finding that does not name the domain's number cannot be acted on")

    def test_deleting_the_sentence_is_a_finding_and_not_a_pass(self):
        doc = "described as the retention window, and no longer."
        found = self.find(self.DOMAIN, doc)
        self.assertEqual(len(found), 1,
                         "removing the sentence must not read as agreement — that is how a guard is "
                         "disarmed by an edit that looks like tidying")
        self.assertIn("guard cannot check it", found[0][3])

    def test_losing_the_domain_constant_is_a_finding(self):
        doc = "described as the retention window, whose DEFAULT is 14 days, and no longer."
        found = self.find("const SomethingElse = 14", doc)
        self.assertEqual(len(found), 1)
        self.assertIn("nothing to compare", found[0][3])

    def test_the_real_repository_still_agrees(self):
        self.assertEqual(cdr.openapi_retention_findings(), [])


class CheckTypeLabelMap(unittest.TestCase):
    """The bridge between the README's display names and the MonitorType values (reviewer [206])."""

    def test_the_map_covers_exactly_the_monitor_types(self):
        self.assertEqual(set(cdr.CHECK_TYPE_LABELS), set(cdr.monitor_type_values().values()))

    def test_every_label_is_non_empty_and_distinct(self):
        labels = list(cdr.CHECK_TYPE_LABELS.values())
        self.assertTrue(all(labels))
        self.assertEqual(len(labels), len(set(labels)),
                         "two types sharing a label make an exactly-once count meaningless")


class PartialResidualClaims(unittest.TestCase):
    """A document may not announce a residual its discharge map does not have (reviewer [206]).

    The sentence that shipped twice contains the word "no" about something else, so these cases
    pin that the guard enumerates POSITIVE phrasings rather than looking for a missing negation.
    """

    def claimed(self, line):
        return any(r.search(line) for r in cdr.PARTIAL_CLAIM_RES)

    def test_the_two_phrasings_that_actually_shipped_are_claims(self):
        self.assertTrue(self.claimed("where **one row is `PARTIAL` and names what is missing**."))
        self.assertTrue(self.claimed("one traceability row is `PARTIAL` and names what it lacks"))
        self.assertTrue(self.claimed("The remaining `PARTIAL` is invariant 13's AUDIT-TRAIL clause"))

    def test_a_negation_is_not_a_claim(self):
        self.assertFalse(self.claimed("where **no row is `PARTIAL` any more**."))
        self.assertFalse(self.claimed("Nothing in the FR-029 map is `PARTIAL` now."))
        self.assertFalse(self.claimed("both former residuals closed, so no FR-029 row is `PARTIAL`"))

    def test_a_sentence_negating_something_else_is_still_a_claim(self):
        self.assertTrue(
            self.claimed("The remaining `PARTIAL` is the audit clause: a write leaves no row today"),
            "a negation about an unrelated noun must not excuse the claim")

    def test_partial_rows_counts_rows_and_not_prose(self):
        rows = cdr.traceability_partial_rows()
        self.assertIn("FR-029", rows)
        self.assertEqual(rows["FR-029"][0], 0,
                         "the FR-029 preamble denies a PARTIAL row; counting the word would invert it")
        self.assertIn("func-async-canary.md", rows["FR-029"][1])

    def test_the_repository_announces_no_phantom_residual(self):
        self.assertEqual(cdr.check_partial_claims(), [])


class CheckTypeListComparison(unittest.TestCase):
    """The same-count mutations as FIXTURES, not edits to the working tree (reviewer P2 at [208]).

    The earlier evidence for these was a harness that rewrote README.md and restored it. That
    proves the guard works on one tree at one moment; it is not a test, and describing it as one
    was the gap. A tiny fixture set stands in for the real 17 types so the cases stay readable.
    """

    WIRE = {"http", "grpc", "ssh", "tcp"}
    LABELS = {"http": "HTTP", "grpc": "gRPC", "ssh": "SSH", "tcp": "TCP"}
    GOOD = "HTTP, TCP, gRPC and SSH"

    def find(self, count, listed, labels=None):
        return cdr.check_type_list_findings(count, listed, self.WIRE, labels or self.LABELS)

    def test_a_correct_list_is_silent(self):
        self.assertEqual(self.find(4, self.GOOD), [])

    def test_same_count_substitution_is_rejected(self):
        out = self.find(4, "HTTP, TCP, GraphQL and SSH")
        self.assertTrue(any("`grpc`" in m and "found 0" in m for m in out), out)

    def test_same_count_duplication_is_rejected(self):
        out = self.find(4, "HTTP, TCP, gRPC and TCP")
        self.assertTrue(any("`ssh`" in m and "found 0" in m for m in out), out)
        self.assertTrue(any("`tcp`" in m and "found 2" in m for m in out), out)

    def test_a_mention_inside_a_parenthetical_is_not_a_second_entry(self):
        self.assertEqual(self.find(4, "HTTP, TCP, gRPC and SSH (tunnels HTTP too)"), [],
                         "prose about one type names others; that is not an entry")

    def test_a_wrong_count_beside_a_correct_list_is_rejected(self):
        self.assertTrue(any("says 3 check types" in m for m in self.find(3, self.GOOD)))

    def test_a_type_with_no_label_is_rejected(self):
        out = self.find(4, self.GOOD, {"http": "HTTP", "grpc": "gRPC", "ssh": "SSH"})
        self.assertTrue(any("`tcp`" in m and "no entry in CHECK_TYPE_LABELS" in m for m in out), out)

    def test_a_label_for_a_type_that_does_not_exist_is_rejected(self):
        out = self.find(4, self.GOOD + " and Gopher", dict(self.LABELS, gopher="Gopher"))
        self.assertTrue(any("`gopher`" in m and "not a MonitorType" in m for m in out), out)

    def test_the_real_readme_and_the_real_constants_agree(self):
        self.assertEqual([m for (_, _, k, m) in cdr.check_enumerations() if k == "enum"], [])


class FR032DischargeCitation(unittest.TestCase):
    """§17.3's citation and BOTH of §17.2's counts, against the artefacts they summarise.

    Every case below calls the PRODUCTION function `cdr.check_fr032_discharge`. My first version
    re-implemented its regexes in the test, so deleting the guard would have left six of seven cases
    passing — reviewer [321]. A test that models a mechanism instead of invoking it is evidence of
    nothing, and `TestBreakingTheGuardBreaksTheseTests` now proves these reach it.
    """

    ROW = ("| 13a | A | behavioural + **source scan** | **DISCHARGED** | "
           "{t} tests, {m} mutations killed (§17.3) |")

    def body(self, cited, row_tests, row_muts, mutation_items):
        """A minimal spec body in the shape the guard reads."""
        return ("### 17.3 fixture\n"
                + "\n".join(f"`{c}`" for c in cited) + "\n\n"
                + "\n".join(f"{i + 1}. mutation {i + 1}" for i in range(mutation_items)) + "\n\n"
                + "### 17.4 next\n" + self.ROW.format(t=row_tests, m=row_muts) + "\n")

    def source(self, declared):
        return "package store\n" + "\n".join(f"func {d}(t *testing.T) {{}}" for d in declared)

    def find(self, cited, declared, row_tests, row_muts, mutation_items):
        return cdr.check_fr032_discharge(self.body(cited, row_tests, row_muts, mutation_items),
                                        self.source(declared))

    def test_an_agreeing_map_is_silent(self):
        self.assertEqual(self.find(["TestA", "TestB"], ["TestA", "TestB"], 2, 3, 3), [])

    def test_an_uncited_declaration_is_reported(self):
        got = self.find(["TestA"], ["TestA", "TestB"], 2, 3, 3)
        self.assertTrue(any("declares TestB" in m for m in got), got)

    def test_a_citation_with_no_declaration_is_reported(self):
        got = self.find(["TestA", "TestGhost"], ["TestA"], 1, 3, 3)
        self.assertTrue(any("cites TestGhost" in m for m in got), got)

    def test_a_stale_test_count_is_reported(self):
        got = self.find(["TestA", "TestB"], ["TestA", "TestB"], 9, 3, 3)
        self.assertTrue(any("says 9 tests" in m for m in got), got)

    # The case [318] found: the first guard checked the test count and left this one free.
    def test_a_stale_mutation_count_is_reported(self):
        got = self.find(["TestA"], ["TestA"], 1, 8, 3)
        self.assertTrue(any("says 8 mutations" in m for m in got), got)

    def test_both_counts_can_be_wrong_at_once(self):
        self.assertEqual(len(self.find(["TestA"], ["TestA"], 5, 8, 3)), 2)

    # The degenerate case: no list at all means the row's count is compared against nothing.
    def test_a_missing_mutation_list_is_reported(self):
        got = self.find(["TestA"], ["TestA"], 1, 7, 0)
        self.assertTrue(any("checked against nothing" in m for m in got), got)

    # Proof that these cases reach the production guard rather than a copy of it: with the guard
    # neutralised, the cases above cannot fail, so at least one must notice.
    # A missing section used to return silently, so deleting §17.3 or §17.5 wholesale left the row
    # still advertising "N tests, M mutations killed" and the guard reporting nothing. The absence
    # is innocent only while nothing claims to be discharged by it.
    def test_a_row_claiming_counts_for_a_section_that_does_not_exist_is_reported(self):
        got = cdr.check_fr032_discharge(self.ROW.format(t=5, m=8), self.source(["TestA"]))
        self.assertTrue(any("which is not in the document" in m for m in got), got)

    def test_a_missing_section_with_no_row_claiming_it_stays_silent(self):
        self.assertEqual(cdr.check_fr032_discharge("nothing here", self.source(["TestA"])), [])

    def test_the_guard_reads_a_second_section_and_row_when_asked(self):
        """10j's discharge reuses this one mechanism rather than a copy of it."""
        body = ("### 17.5 fixture\n`TestOnly`\n\n1. one\n2. two\n\n## 18 next\n"
                + "| 10j | B1 | migration | **DISCHARGED** | 1 tests, 9 mutations killed |\n")
        got = cdr.check_fr032_discharge(body, self.source(["TestOnly"]),
                                        section="### 17.5", ends="## 18", row="10j")
        self.assertTrue(any("10j row says 9 mutations; \u00a717.5 enumerates 2" in m for m in got), got)

    def test_breaking_the_guard_breaks_these_tests(self):
        real = cdr.check_fr032_discharge
        try:
            cdr.check_fr032_discharge = lambda *a, **k: []
            self.assertEqual(self.find(["TestA"], ["TestA"], 9, 9, 3), [],
                             "a neutralised guard must report nothing — this documents the shape")
        finally:
            cdr.check_fr032_discharge = real
        self.assertTrue(self.find(["TestA"], ["TestA"], 9, 9, 3),
                        "with the real guard restored the same input must be reported")

    def test_the_repository_itself_agrees(self):
        self.assertEqual(cdr.check_fr032_discharge(
            cdr.read("docs/specs/func-expected-run-ledger.md"),
            cdr.read("internal/store/revisiontimeline_internal_test.go")), [])


class FR032AuditTotals(unittest.TestCase):
    """§17.2's stated totals against the rows they summarise.

    The section read "65 invariants ... 30 to specify" beside a table already holding 66 rows and
    28, through 13a's addition and §17.4's specifications: a total typed next to its own table is
    the one number nobody re-derives. Every case here calls the production
    `cdr.check_fr032_audit_totals`, and `test_breaking_the_guard_breaks_these_tests` proves it.
    """

    # 7 invariants — 1 covered, 1 specified, 1 discharged, 1 withdrawn, 3 to specify (2 in B2, 1 in C).
    ROWS = ("| 1 | B2 | behavioural | **TO SPECIFY** | note |\n"
            "| 2 | B2 | behavioural | **TO SPECIFY** | note |\n"
            "| 3 | C | schema | **TO SPECIFY** | note |\n"
            "| 4 | A | behavioural | **covered** | note |\n"
            "| 5 | A | source scan | **SPECIFIED (§17.4)** | note |\n"
            "| 6 | A | behavioural | **DISCHARGED** | note |\n"
            "| 7 | B1 | — | **n/a, a withdrawal** | note |\n")

    HEADING = ("The discharge audit — 7 invariants: 1 covered, 1 specified, 1 discharged, "
               "1 withdrawn, 3 to specify")
    RESULT = ("7 invariants — 1 covered, 1 SPECIFIED by §17.4, 1 DISCHARGED by phase A, "
              "1 withdrawn, 3 to specify (2 in B2, 1 in C).")

    def find(self, heading=None, result=None, rows=None, prose="", bold=True):
        """A minimal §17.2 in the shape the guard reads — then the guard itself, not a model of it."""
        span = ("**Result: %s**" if bold else "Result: %s") % (self.RESULT if result is None else result)
        body = ("### 17.2 " + (self.HEADING if heading is None else heading) + "\n\n"
                + "it asks one question of each invariant.\n\n" + span + "\n" + prose + "\n\n"
                + "| # | Phase | Kind | Status | Note |\n| --- | --- | --- | --- | --- |\n"
                + (self.ROWS if rows is None else rows) + "\n### 17.3 next\n")
        return cdr.check_fr032_audit_totals(body, "fixture.md")

    def test_totals_that_match_their_table_are_silent(self):
        self.assertEqual(self.find(), [])

    def test_a_stale_total_in_the_result_span_is_reported(self):
        got = self.find(result=self.RESULT.replace("7 invariants", "6 invariants"))
        self.assertTrue(any("**Result:** span says 6 invariants; its table holds 7" in m for m in got), got)

    def test_a_stale_total_in_the_heading_is_reported(self):
        got = self.find(heading=self.HEADING.replace("7 invariants", "6 invariants"))
        self.assertTrue(any("heading says 6 invariants; its table holds 7" in m for m in got), got)

    # The heading and the Result span are checked SEPARATELY. Requiring each tally merely
    # "somewhere in §17.2" let one region lose a number while the other still satisfied the guard.
    def test_a_tally_dropped_from_only_one_region_is_reported(self):
        got = self.find(result=self.RESULT.replace(", 1 withdrawn", ""))
        self.assertTrue(any('**Result:** span no longer states' in m and 'withdrawn' in m for m in got), got)
        self.assertFalse(any('heading no longer states' in m and 'withdrawn' in m for m in got), got)

    def test_the_two_regions_disagreeing_with_each_other_is_reported(self):
        got = self.find(heading=self.HEADING.replace("1 covered", "2 covered"))
        self.assertTrue(any("heading says 2 covered; its table holds 1" in m for m in got), got)

    def test_a_wrong_phase_breakdown_is_reported(self):
        got = self.find(result=self.RESULT.replace("(2 in B2, 1 in C)", "(1 in B2, 1 in C)"))
        self.assertTrue(any('breaks "to specify" down as' in m for m in got), got)

    def test_a_phase_missing_from_the_breakdown_is_reported(self):
        got = self.find(result=self.RESULT.replace("(2 in B2, 1 in C)", "(2 in B2)"))
        self.assertTrue(any('breaks "to specify" down as' in m for m in got), got)

    def test_a_row_whose_status_is_unreadable_is_reported_by_id(self):
        got = self.find(rows=self.ROWS.replace("| 5 | A | source scan | **SPECIFIED (§17.4)** |",
                                               "| 5 | A | source scan | **SPECIFED (§17.4)** |"))
        self.assertTrue(any("row(s) 5 carry no status" in m for m in got), got)

    def test_removing_the_result_span_is_reported(self):
        got = self.find(bold=False)
        self.assertTrue(any("no bold **Result: ...** span" in m for m in got), got)

    # The case that made the guard scan a DECLARED region instead of all of §17.2. This spec keeps
    # every rejection, so its prose quotes the superseded totals on purpose; a guard reading all the
    # prose reported the very drift the paragraph was explaining.
    def test_prose_quoting_the_superseded_totals_does_not_trip_the_guard(self):
        self.assertEqual(self.find(prose='\nthey read "65 invariants ... 30 to specify" while the '
                                         'table already held 66 rows and 28.\n'), [])

    def test_breaking_the_guard_breaks_these_tests(self):
        real = cdr.check_fr032_audit_totals
        try:
            cdr.check_fr032_audit_totals = lambda *a, **k: []
            self.assertEqual(self.find(bold=False), [],
                             "a neutralised guard must report nothing — this documents the shape")
        finally:
            cdr.check_fr032_audit_totals = real
        self.assertTrue(self.find(bold=False),
                        "with the real guard restored the same input must be reported")

    def test_the_repository_itself_agrees(self):
        self.assertEqual(cdr.check_fr032_audit_totals(
            cdr.read("docs/specs/func-expected-run-ledger.md")), [])


class TheSuiteRunsWhollyHoweverItIsInvoked(unittest.TestCase):
    """`unittest.main()` sat in the MIDDLE of this file, with seven classes defined after it.

    `python3 -m unittest scripts/check_docs_references_test.py` imports the module and collected
    all 74; `python3 scripts/check_docs_references_test.py` executed the guard first, exited before
    those classes were even defined, and reported `Ran 26 tests ... OK`. A third of the suite,
    including BOTH FR-032 guard classes, and green either way. Moving the block is not the fix —
    appending a class after it is the natural next edit, so the shape is asserted instead.
    """

    def test_nothing_is_defined_after_the_main_guard(self):
        source = pathlib.Path(__file__).read_text(encoding="utf-8")
        tree = ast.parse(source)
        guards = [n for n in tree.body
                  if isinstance(n, ast.If) and "__main__" in ast.dump(n.test)]
        self.assertEqual(len(guards), 1, "exactly one __main__ guard is expected")
        after = [n for n in tree.body
                 if isinstance(n, (ast.ClassDef, ast.FunctionDef)) and n.lineno > guards[0].lineno]
        self.assertEqual([n.name for n in after], [],
                         "these are defined after `unittest.main()`, so running this file as a "
                         "script exits before they exist and reports a green partial suite")


class FR032DrainSurfaces(unittest.TestCase):
    """§13.0's rollback-and-drain rule against the surfaces and terminal paths in the tree.

    The approved paragraph named `pull_jobs` TTL expiry as "the" drain and generalized a job-shaped
    sentence to all "in-flight V4 work", while V4-capable `pull_tests` rows exist too and each
    surface has TWO terminal paths (reviewer [387]). Every case calls the production
    `cdr.check_fr032_drain_surfaces`; the last one proves they reach it.
    """

    MIGS = {"00101.sql": (
        "ALTER TABLE pull_jobs ADD CONSTRAINT pull_jobs_protocol_version_check "
        "CHECK (protocol_version IN (1, 2, 3, 4));\n"
        "ALTER TABLE pull_tests ADD CONSTRAINT pull_tests_protocol_version_check "
        "CHECK (protocol_version IN (1, 2, 3, 4));\n"
        "-- +goose Down\n"
        "ALTER TABLE pull_jobs ADD CONSTRAINT pull_jobs_protocol_version_check "
        "CHECK (protocol_version IN (1, 2, 3));\n"
        "ALTER TABLE pull_tests ADD CONSTRAINT pull_tests_protocol_version_check "
        "CHECK (protocol_version IN (1, 2, 3));\n")}

    STORES = {"pull.go": (
        "func (s *Store) AckPullJobs() {\n_ = `DELETE FROM pull_jobs WHERE claim_token = x`\n}\n"
        "func (s *Store) PurgeExpiredPullJobs() {\n_ = `DELETE FROM pull_jobs WHERE expires_at`\n}\n"
        "func (s *Store) GetPullTestResult() {\n_ = `DELETE FROM pull_tests WHERE result`\n}\n"
        "func (s *Store) PurgeExpiredPullTests() {\n_ = `DELETE FROM pull_tests WHERE expires_at`\n}\n")}

    GOOD = ("**Rollback and drain.** `pull_jobs` terminates by `AckPullJobs` or "
            "`PurgeExpiredPullJobs`; `pull_tests` by `GetPullTestResult` or "
            "`PurgeExpiredPullTests`.\n\n### 13.1 next\n")

    def find(self, para=None, migs=None, stores=None):
        return cdr.check_fr032_drain_surfaces(para if para is not None else self.GOOD,
                                              migs or self.MIGS, stores or self.STORES, "fixture.md")

    def test_a_rule_naming_every_surface_and_path_is_silent(self):
        self.assertEqual(self.find(), [])

    def test_a_surface_left_out_entirely_is_reported(self):
        got = self.find(self.GOOD.replace("`pull_tests` by `GetPullTestResult` or "
                                          "`PurgeExpiredPullTests`.", "."))
        self.assertTrue(any("never names `pull_tests`" in m for m in got), got)

    # The defect [387] found: expiry standing in for the whole drain.
    def test_expiry_as_the_only_route_is_reported(self):
        got = self.find(self.GOOD.replace("`AckPullJobs` or ", ""))
        self.assertTrue(any("does not cite `AckPullJobs`" in m for m in got), got)

    def test_a_consuming_read_left_uncited_is_reported(self):
        got = self.find(self.GOOD.replace("`GetPullTestResult`", "the caller"))
        self.assertTrue(any("does not cite `GetPullTestResult`" in m for m in got), got)

    def test_deleting_the_paragraph_is_reported(self):
        got = self.find("### 13.1 nothing here\n")
        self.assertTrue(any("no longer carries" in m for m in got), got)

    def _with_probe_surface(self, versions):
        migs = dict(self.MIGS)
        migs["00102.sql"] = ("ALTER TABLE pull_probes ADD CONSTRAINT "
                             f"pull_probes_protocol_version_check CHECK (protocol_version IN ({versions}));")
        stores = dict(self.STORES)
        stores["probe.go"] = "func (s *Store) PurgePullProbes() {\n_ = `DELETE FROM pull_probes WHERE x`\n}\n"
        return migs, stores

    # The set is DERIVED, not hardcoded: a third surface that can hold a V4 row must be demanded.
    def test_a_new_surface_admitting_generation_4_is_reported_until_the_rule_names_it(self):
        migs, stores = self._with_probe_surface("1, 4")
        got = self.find(migs=migs, stores=stores)
        self.assertTrue(any("never names `pull_probes`" in m for m in got), got)

    # The pair the reviewer required at [390]. Carrying a protocol_version CHECK is NOT the same as
    # being V4-capable, and this guard's first version conflated them — its own "third surface"
    # mutation added `IN (1)` and called it V4-capable, so the evidence rested on a false premise.
    def test_a_new_surface_capped_below_4_is_NOT_required(self):
        migs, stores = self._with_probe_surface("1, 2, 3")
        self.assertEqual(self.find(migs=migs, stores=stores), [])

    # Reviewer [402]: order by PARSED NUMERIC version, not path. With 9 and 10 the two disagree —
    # lexically "10" sorts before "9", so a lexical scan would let version 9's definition win.
    def test_the_later_numeric_version_wins_even_unpadded(self):
        migs = dict(self.MIGS)
        migs["9_widen.sql"] = ("ALTER TABLE pull_probes ADD CONSTRAINT "
                               "pull_probes_protocol_version_check CHECK (protocol_version IN (1, 4));")
        migs["10_narrow.sql"] = ("ALTER TABLE pull_probes ADD CONSTRAINT "
                                 "pull_probes_protocol_version_check CHECK (protocol_version IN (1, 2, 3));")
        stores = {**self.STORES,
                  "probe.go": "func (s *Store) PurgePullProbes() {\n_ = `DELETE FROM pull_probes WHERE x`\n}\n"}
        # Version 10 narrows below 4, so pull_probes is NOT a V4 surface and §13.0 must not be
        # required to name it. Lexical order would read version 9 last and demand it.
        self.assertEqual(self.find(migs=migs, stores=stores), [])

    def test_the_later_numeric_version_wins_when_it_widens(self):
        """The same ordering in the other direction, so the fixture cannot pass by always-silence."""
        migs = dict(self.MIGS)
        migs["9_narrow.sql"] = ("ALTER TABLE pull_probes ADD CONSTRAINT "
                                "pull_probes_protocol_version_check CHECK (protocol_version IN (1, 2, 3));")
        migs["10_widen.sql"] = ("ALTER TABLE pull_probes ADD CONSTRAINT "
                                "pull_probes_protocol_version_check CHECK (protocol_version IN (1, 4));")
        stores = {**self.STORES,
                  "probe.go": "func (s *Store) PurgePullProbes() {\n_ = `DELETE FROM pull_probes WHERE x`\n}\n"}
        got = self.find(migs=migs, stores=stores)
        self.assertTrue(any("never names `pull_probes`" in m for m in got), got)

    # 00101's own Down narrows both CHECKs back to 3. Reading Down halves empties the derived set,
    # and an empty set would pass on ANY wording — so the emptiness must itself be reported.
    def test_reading_the_down_half_empties_the_set_and_is_reported(self):
        migs = {p: t.replace("-- +goose Down", "-- (not a down marker)")
                for p, t in self.MIGS.items()}
        got = self.find(migs=migs)
        self.assertTrue(any("checked against an empty set" in m for m in got), got)

    def test_a_surface_whose_column_is_later_dropped_leaves_the_set(self):
        migs, stores = self._with_probe_surface("1, 4")
        migs["00103.sql"] = "ALTER TABLE pull_probes DROP COLUMN IF EXISTS protocol_version;"
        self.assertEqual(self.find(migs=migs, stores=stores), [])

    def test_a_surface_no_function_deletes_from_is_reported(self):
        """Otherwise the guard would pass on any wording for that surface."""
        got = self.find(self.GOOD, stores={"empty.go": "package store\n"})
        self.assertTrue(any("no store function deletes from" in m for m in got), got)

    def test_no_generation_4_constraint_in_the_migrations_is_reported(self):
        got = self.find(migs={"none.sql": "SELECT 1;"})
        self.assertTrue(any("checked against an empty set" in m for m in got), got)

    # TRUNCATE is scanned too, with ONE allowlisted exclusion: the exact plain function TruncateAll
    # in internal/testdb/testdb.go — (*Store).TruncateAll in internal/store/store.go until iter-0230.
    # "The scan pattern happens not to match it" is not a decision (reviewer [392]).
    HELPER = "package testdb\nfunc TruncateAll() {\n_ = `TRUNCATE pull_jobs, pull_tests`\n}\n"
    ALLOWED = {"internal/testdb/testdb.go": HELPER}

    def test_the_allowlisted_test_helper_is_not_a_terminal_path(self):
        self.assertEqual(self.find(stores={**self.STORES, **self.ALLOWED}), [])

    def test_an_operational_truncate_elsewhere_is_reported(self):
        got = self.find(stores={**self.STORES, **self.ALLOWED,
                                "internal/store/reaper.go":
                                "package store\nfunc (s *Store) ReapRegion() {\n_ = `TRUNCATE pull_jobs`\n}\n"})
        self.assertTrue(any("ReapRegion TRUNCATEs `pull_jobs`" in m for m in got), got)

    # The allowlist is the exact receiver AND function, not the file.
    def test_another_function_in_the_same_file_truncating_a_surface_is_reported(self):
        allowed = dict(self.ALLOWED)
        allowed["internal/testdb/testdb.go"] += ("func WipePull() {\n"
                                                 "_ = `TRUNCATE pull_tests`\n}\n")
        got = self.find(stores={**self.STORES, **allowed})
        self.assertTrue(any("WipePull TRUNCATEs `pull_tests`" in m for m in got), got)

    def test_the_same_helper_name_on_another_receiver_is_reported(self):
        got = self.find(stores={**self.STORES, **self.ALLOWED,
                                "internal/store/other.go":
                                "package store\nfunc (h *Helper) TruncateAll() {\n_ = `TRUNCATE pull_jobs`\n}\n"})
        self.assertTrue(any("(*Helper).TruncateAll" in m for m in got), got)

    # The allowlisted function has NO receiver: a method of that name in the allowlisted file is
    # another function.
    def test_a_method_of_the_helper_name_in_the_allowlisted_file_is_reported(self):
        allowed = dict(self.ALLOWED)
        allowed["internal/testdb/testdb.go"] += ("func (s *Store) TruncateAll() {\n"
                                                 "_ = `TRUNCATE pull_jobs`\n}\n")
        got = self.find(stores={**self.STORES, **allowed})
        self.assertTrue(any("internal/testdb/testdb.go:6 — (*Store).TruncateAll TRUNCATEs" in m for m in got), got)

    # iter-0230 B: the helper's old place is no longer allowlisted.
    def test_the_old_store_method_is_reported(self):
        got = self.find(stores={**self.STORES, **self.ALLOWED,
                                "internal/store/store.go":
                                "package store\nfunc (s *Store) TruncateAll() {\n_ = `TRUNCATE pull_jobs`\n}\n"})
        self.assertTrue(any(m.startswith("internal/store/store.go:3 — (*Store).TruncateAll TRUNCATEs")
                            for m in got), got)

    # Reviewer [401]: `endswith` allowlisted any prefix carrying that tail. Only the literal
    # repo-relative path is silent; a suffix collision is reported.
    def test_a_suffix_colliding_path_is_not_allowlisted(self):
        got = self.find(stores={**self.STORES, **self.ALLOWED,
                                "other/internal/testdb/testdb.go": self.HELPER})
        self.assertTrue(any("other/internal/testdb/testdb.go" in m for m in got), got)
        self.assertFalse(any(m.startswith("internal/testdb/testdb.go") for m in got),
                         f"the literal allowlisted path must stay silent: {got}")

    # Reviewer [407]: `.lstrip("./")` strips a character SET, not a prefix, so a traversal path
    # collapsed to the allowlisted literal and walked past the check.
    def test_a_traversal_path_is_not_allowlisted(self):
        got = self.find(stores={**self.STORES, **self.ALLOWED,
                                "../internal/testdb/testdb.go": self.HELPER})
        self.assertTrue(any("../internal/testdb/testdb.go" in m for m in got), got)
        self.assertFalse(any(m.startswith("internal/testdb/testdb.go") for m in got),
                         f"the literal allowlisted path must stay silent: {got}")

    def test_the_allowlisted_path_is_recognised_when_written_with_a_dot_prefix(self):
        """Normalized comparison: `./internal/testdb/testdb.go` is the same file."""
        self.assertEqual(self.find(stores={**self.STORES,
                                           "./internal/testdb/testdb.go": self.HELPER}), [])

    def test_a_truncate_of_a_table_that_cannot_hold_v4_is_ignored(self):
        self.assertEqual(self.find(stores={**self.STORES, **self.ALLOWED,
                                           "internal/store/x.go":
                                           "package store\nfunc (s *Store) Wipe() {\n_ = `TRUNCATE sessions, users`\n}\n"}), [])

    def test_breaking_the_guard_breaks_these_tests(self):
        real = cdr.check_fr032_drain_surfaces
        try:
            cdr.check_fr032_drain_surfaces = lambda *a, **k: []
            self.assertEqual(self.find("### 13.1 nothing here\n"), [],
                             "a neutralised guard must report nothing — this documents the shape")
        finally:
            cdr.check_fr032_drain_surfaces = real
        self.assertTrue(self.find("### 13.1 nothing here\n"),
                        "with the real guard restored the same input must be reported")

    # iter-0230 B: the helper that empties every table left internal/store for internal/testdb. A
    # scanned set that does not hold it passes on any truncate anywhere else, because it sees none.
    # The proof is the guard's own answer with nothing allowlisted: exactly one TRUNCATE of a V4
    # surface in the whole tree, in the allowlisted function.
    def test_the_scanned_set_holds_the_one_allowlisted_truncate(self):
        stores = cdr.fr032_store_sources()
        seen = [p for p, text in stores.items()
                if any(re.search(r"\bTRUNCATE\b", l) and re.search(r"\bpull_jobs\b", l) for l in text.split("\n"))]
        self.assertEqual(seen, ["internal/testdb/testdb.go"],
                         "the drain guard's scanned set must hold the test helper's TRUNCATE of pull_jobs")
        self.assertFalse(any(p.endswith("_test.go") for p in stores), "tests are not product code")
        migs = {p: cdr.read(p) for p in sorted(glob.glob("internal/store/migrations/*.sql"))}
        got = [m for m in cdr.check_fr032_drain_surfaces(
            cdr.read("docs/specs/func-expected-run-ledger.md"), migs, stores, allowed_truncate=None)
            if "TRUNCATEs" in m]
        path, recv, fn = cdr.FR032_ALLOWED_TRUNCATE
        self.assertEqual(len({m.split(" — ")[0] for m in got}), 1, got)
        self.assertTrue(all(m.startswith(path + ":") and f" — {fn} TRUNCATEs" in m for m in got), got)

    def test_the_repository_itself_agrees(self):
        migs = {p: cdr.read(p) for p in sorted(glob.glob("internal/store/migrations/*.sql"))}
        stores = cdr.fr032_store_sources()
        self.assertEqual(cdr.check_fr032_drain_surfaces(
            cdr.read("docs/specs/func-expected-run-ledger.md"), migs, stores), [])


class FR032TransportMatrix(unittest.TestCase):
    """§16.1's half-deployment rows must say WHICH transports they apply to.

    They need a WIRE between core and executor, so they cannot arise for a pure in-process
    `role=all` — where the safety proof is the FLAG (invariant 10k), not a withheld announcement
    there is nobody to make. Stated generally the matrix promised a protection absent from the most
    common deployment, the same defect §13.0 had (reviewer [415], confirming [413]).
    """

    ROWS = ("| Transport | Half-deploy rows 2 and 3 | What makes V4 safe there |\n"
            "| --- | --- | --- |\n"
            "| AMQP | apply | its workers announce V4 and `ledger.carrier_enabled` is on |\n"
            "| pull | apply | its agents announce V4 and `ledger.carrier_enabled` is on |\n"
            "| in-process (pure `role=all`) | **impossible** | the FLAG alone: with "
            "`ledger.carrier_enabled` false, invariant **10k** proves the resolved map stamps "
            "nothing above 3 |\n"
            "| `role=all` with `pull.regions` | apply, for those regions only | its agents "
            "announce V4 and `ledger.carrier_enabled` is on; the local executor is excluded |\n")

    def find(self, rows=None):
        body = "### 16.1 fixture\n\nprose\n\n" + (self.ROWS if rows is None else rows) + "\n## 17 next\n"
        return cdr.check_fr032_transport_matrix(body, "fixture.md")

    def test_a_fully_scoped_matrix_is_silent(self):
        self.assertEqual(self.find(), [])

    def test_no_applicability_table_at_all_is_reported(self):
        self.assertEqual(len(self.find("prose only, no table\n")), 1)
        self.assertIn("no transport-applicability table", self.find("prose only, no table\n")[0])

    def test_a_missing_context_is_reported_by_name(self):
        got = self.find(self.ROWS.replace("| in-process (pure `role=all`) | **impossible** | the FLAG alone: with "
                                          "`ledger.carrier_enabled` false, invariant **10k** proves the resolved map "
                                          "stamps nothing above 3 |\n", ""))
        self.assertTrue(any('does not cover "in-process"' in m for m in got), got)

    def test_the_role_all_pull_context_is_required_too(self):
        rows = "\n".join(l for l in self.ROWS.split("\n") if "pull.regions" not in l)
        got = self.find(rows)
        self.assertTrue(any('does not cover "role=all with pull regions"' in m for m in got), got)

    # The finding itself: in-process cannot host a half-deployed cluster.
    def test_in_process_claiming_the_rows_apply_is_reported(self):
        got = self.find(self.ROWS.replace("| **impossible** |", "| apply |"))
        self.assertTrue(any("require a wire" in m for m in got), got)

    def test_the_in_process_row_must_cite_the_flag(self):
        got = self.find(self.ROWS.replace("`ledger.carrier_enabled` false", "the setting false"))
        self.assertTrue(any("does not cite the flag" in m for m in got), got)

    def test_the_in_process_row_must_cite_10k(self):
        got = self.find(self.ROWS.replace("invariant **10k** proves", "it is proven"))
        self.assertTrue(any("does not cite invariant 10k" in m for m in got), got)

    def test_a_wire_transport_marked_impossible_is_reported(self):
        got = self.find(self.ROWS.replace("| AMQP | apply |", "| AMQP | impossible |"))
        self.assertTrue(any("that transport has a wire" in m for m in got), got)

    def test_a_context_with_no_safety_mechanism_is_reported(self):
        got = self.find(self.ROWS.replace(
            "| pull | apply | its agents announce V4 and `ledger.carrier_enabled` is on |",
            "| pull | apply |  |"))
        self.assertTrue(any('context "pull" names no safety mechanism' in m for m in got), got)

    # Reviewer [417]: role=all with pull.regions is itself a WIRE context. It may explain the local
    # exclusion, but only after stating announcement AND gate — a nonempty cell is not that claim.
    def test_a_wire_row_losing_its_announcement_is_reported(self):
        got = self.find(self.ROWS.replace(
            "| `role=all` with `pull.regions` | apply, for those regions only | its agents "
            "announce V4 and `ledger.carrier_enabled` is on; the local executor is excluded |",
            "| `role=all` with `pull.regions` | apply, for those regions only | the pull rule, "
            "not the local one; `ledger.carrier_enabled` gates it |"))
        self.assertTrue(any("does not say WHO announces V4" in m for m in got), got)

    def test_a_wire_row_losing_its_gate_is_reported(self):
        got = self.find(self.ROWS.replace(
            "| `role=all` with `pull.regions` | apply, for those regions only | its agents "
            "announce V4 and `ledger.carrier_enabled` is on; the local executor is excluded |",
            "| `role=all` with `pull.regions` | apply, for those regions only | its agents "
            "announce V4; the local executor is excluded |"))
        self.assertTrue(any("does not name `ledger.carrier_enabled`" in m for m in got), got)

    # The label is not the mechanism: this is the shape my first version passed on.
    def test_the_word_announcement_in_a_label_does_not_satisfy_the_check(self):
        got = self.find(self.ROWS.replace(
            "| AMQP | apply | its workers announce V4 and `ledger.carrier_enabled` is on |",
            "| AMQP | apply | announcement plus the gate: `ledger.carrier_enabled` and a queue "
            "prefix its workers have |"))
        self.assertTrue(any("does not say WHO announces V4" in m for m in got), got)

    # Found by probing rather than asked for: `rows[key] = …` let a second row for the same context
    # overwrite the first, so a duplicate that AGREED would be absorbed unseen.
    def test_a_duplicated_context_is_reported(self):
        got = self.find(self.ROWS + "| AMQP | apply | announcement plus the gate |\n")
        self.assertTrue(any('lists "AMQP" more than once' in m for m in got), got)

    def test_breaking_the_guard_breaks_these_tests(self):
        real = cdr.check_fr032_transport_matrix
        try:
            cdr.check_fr032_transport_matrix = lambda *a, **k: []
            self.assertEqual(self.find("prose only, no table\n"), [],
                             "a neutralised guard must report nothing — this documents the shape")
        finally:
            cdr.check_fr032_transport_matrix = real
        self.assertTrue(self.find("prose only, no table\n"),
                        "with the real guard restored the same input must be reported")

    def test_the_repository_itself_agrees(self):
        self.assertEqual(cdr.check_fr032_transport_matrix(
            cdr.read("docs/specs/func-expected-run-ledger.md")), [])


class FR032CarrierGateContract(unittest.TestCase):
    """"Defaults false" describes ABSENCE. It says nothing about an operator supplying `true`.

    Accepting it lets a B1 binary publish V4 before `DueAt` exists (10h); coercing it to false
    silently is the self-healing AGENTS.md forbids. So the contract states both phases explicitly,
    names the validating owner and the construction path, and this guard requires all of it
    (reviewer [423]).
    """

    TABLE = ("| Phase | `ledger.carrier_enabled` absent or `false` | `ledger.carrier_enabled: true` |\n"
             "| --- | --- | --- |\n"
             "| **B1** | accepted, inert | **REFUSED at startup.** `(*Config).Validate` "
             "(`internal/config/config.go:552`) errors, naming the key |\n"
             "| **B2** | accepted | accepted; the same snapshot reaches selection in the atomic "
             "payload change |\n"
             "\nowned through `internal/cli/cli.go:1067`\n")

    def find(self, body=None):
        return cdr.check_fr032_carrier_gate_contract(self.TABLE if body is None else body, "fixture.md")

    def test_a_complete_contract_is_silent(self):
        self.assertEqual(self.find(), [])

    def test_no_contract_table_is_reported(self):
        got = self.find("`ledger.carrier_enabled` defaults to false.\n")
        self.assertTrue(any("no `ledger.carrier_enabled` phase contract table" in m for m in got), got)

    def test_b1_accepting_true_is_reported(self):
        got = self.find(self.TABLE.replace("**REFUSED at startup.**", "Accepted."))
        self.assertTrue(any("does not say B1 REFUSES" in m for m in got), got)

    def test_a_refusal_with_no_owner_is_reported(self):
        got = self.find(self.TABLE.replace("`(*Config).Validate` (`internal/config/config.go:552`) errors, naming the key",
                                           "the process errors"))
        self.assertTrue(any("names no validating owner" in m for m in got), got)

    def test_b2_untied_from_the_atomic_change_is_reported(self):
        got = self.find(self.TABLE.replace("in the atomic payload change", "when convenient"))
        self.assertTrue(any("does not tie the gate to the ATOMIC" in m for m in got), got)

    def test_a_missing_phase_row_is_reported(self):
        rows = "\n".join(l for l in self.TABLE.split("\n") if not l.startswith("| **B2**"))
        got = self.find(rows)
        self.assertTrue(any("has no B2 row" in m for m in got), got)

    # Citations are checked in the contract's OWN section: scanning the whole document let an
    # unrelated mention of the same path satisfy the check.
    def test_an_uncited_scheduler_path_is_reported(self):
        got = self.find(self.TABLE.replace("owned through `internal/cli/cli.go:1067`", "owned somewhere"))
        self.assertTrue(any("scheduler construction path" in m for m in got), got)

    def test_breaking_the_guard_breaks_these_tests(self):
        real = cdr.check_fr032_carrier_gate_contract
        try:
            cdr.check_fr032_carrier_gate_contract = lambda *a, **k: []
            self.assertEqual(self.find("nothing\n"), [],
                             "a neutralised guard must report nothing — this documents the shape")
        finally:
            cdr.check_fr032_carrier_gate_contract = real
        self.assertTrue(self.find("nothing\n"),
                        "with the real guard restored the same input must be reported")

    def test_the_repository_itself_agrees(self):
        self.assertEqual(cdr.check_fr032_carrier_gate_contract(
            cdr.read("docs/specs/func-expected-run-ledger.md")), [])


class LineCitationsLandOnSomething(unittest.TestCase):
    """The `file.go:NNN` guard, tested on the shapes the drift it was written for actually took.

    FR-032's spec cited thirty-three exact lines; by the time its last phase landed, thirteen of
    them pointed at whitespace, a closing brace or an unrelated statement, and this checker passed
    the whole time because it validated the PATH and never the LINE. The guard is deliberately weak
    — it cannot tell a citation that landed on the WRONG statement from one that landed on the right
    one — so its two positive cases and its two negative ones are asserted separately, or "weak"
    would quietly become "does nothing".
    """

    def run_guard(self, doc_text, code_text):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            (root / "internal" / "store").mkdir(parents=True)
            (root / "internal" / "store" / "sample.go").write_text(code_text, encoding="utf-8")
            doc = root / "docs"
            doc.mkdir()
            (doc / "runbook.md").write_text(doc_text, encoding="utf-8")
            cwd = os.getcwd()
            living = cdr.LIVING
            try:
                os.chdir(root)
                cdr.LIVING = ["docs/runbook.md"]
                return [m for (_, _, _, m) in cdr.check_line_citations()]
            finally:
                cdr.LIVING = living
                os.chdir(cwd)

    CODE = "package store\n\nfunc Thing() {\n\treturn\n}\n"

    def test_a_citation_on_a_real_statement_passes(self):
        self.assertEqual(
            self.run_guard("See `internal/store/sample.go:3`.\n", self.CODE), [])

    def test_a_citation_on_a_bare_closing_brace_is_flagged(self):
        found = self.run_guard("See `internal/store/sample.go:5`.\n", self.CODE)
        self.assertEqual(len(found), 1, found)
        self.assertIn("bare delimiter", found[0])

    def test_a_citation_on_a_blank_line_is_flagged(self):
        found = self.run_guard("See `internal/store/sample.go:2`.\n", self.CODE)
        self.assertEqual(len(found), 1, found)

    def test_a_citation_past_end_of_file_is_flagged(self):
        found = self.run_guard("See `internal/store/sample.go:900`.\n", self.CODE)
        self.assertEqual(len(found), 1, found)
        self.assertIn("past end of file", found[0])

    def test_a_span_citation_checks_its_first_line(self):
        self.assertEqual(
            self.run_guard("See `internal/store/sample.go:3-5`.\n", self.CODE), [])
        self.assertEqual(
            len(self.run_guard("See `internal/store/sample.go:5-9`.\n", self.CODE)), 1)

    def test_a_path_that_does_not_exist_is_left_to_the_path_guard(self):
        # Two guards reporting one defect is two lines an operator has to reconcile; the path
        # check above already names a missing file, so this one stays silent about it.
        self.assertEqual(
            self.run_guard("See `internal/store/gone.go:3`.\n", self.CODE), [])


class PinnedLineCitationsAreReadAtTheirCommit(unittest.TestCase):
    """A citation followed by (at `<sha>`) names the line as it was in that commit (iter-0220).

    `sec-hardening-3.md` cites `monitors.go:766-775` (at `7744e95`): the code a finding was found
    in. A lock added above that line moved the tree's line 766 onto a blank, and the guard reported
    a historical record as drift. A pinned citation is therefore read from its commit, and only from
    it: it must still land on something THERE, and a pin to a commit that does not exist is a defect
    of its own. A marker pins only the citation it directly follows (code review P2-5).
    """

    CODE = "package store\n\nfunc Thing() {\n\treturn\n}\n"
    MOVED = "package store\n\n\n\nfunc Thing() {\n\treturn\n}\n"

    def run_guard(self, doc_text, git=True):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            code = root / "internal" / "store" / "sample.go"
            code.parent.mkdir(parents=True)
            code.write_text(self.CODE, encoding="utf-8")
            sha = "0000000"
            if git:
                import subprocess
                run = lambda *a: subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@example.invalid",
                                                 *a], cwd=root, check=True, capture_output=True, text=True)
                run("init", "-q")
                run("add", ".")
                run("commit", "-q", "-m", "pin")
                sha = run("rev-parse", "--short=7", "HEAD").stdout.strip()
            code.write_text(self.MOVED, encoding="utf-8")  # the tree moves on after the pin
            (root / "docs").mkdir()
            (root / "docs" / "runbook.md").write_text(doc_text.replace("SHA", sha), encoding="utf-8")
            cwd, living = os.getcwd(), cdr.LIVING
            try:
                os.chdir(root)
                cdr.LIVING = ["docs/runbook.md"]
                return [m for (_, _, _, m) in cdr.check_line_citations()]
            finally:
                cdr.LIVING = living
                os.chdir(cwd)

    def test_a_pinned_citation_is_read_at_its_commit_not_in_the_tree(self):
        # Line 3 is `func Thing() {` in the commit and blank in the tree.
        self.assertEqual(self.run_guard("| x | `internal/store/sample.go:3-4` (at `SHA`) |\n"), [])

    def test_the_same_citation_unpinned_is_still_flagged(self):
        found = self.run_guard("| x | `internal/store/sample.go:3-4` |\n")
        self.assertEqual(len(found), 1, found)

    def test_a_pinned_citation_on_a_blank_line_of_its_commit_is_flagged(self):
        found = self.run_guard("| x | `internal/store/sample.go:2` (at `SHA`) |\n")
        self.assertEqual(len(found), 1, found)
        self.assertIn("(at ", found[0])

    def test_a_pin_covers_only_the_citation_it_directly_follows(self):
        # Code review P2-5: an unmarked citation followed, in the same cell, by another one's pin
        # is read in the TREE — line 3 there is blank, so it is flagged; the pinned one passes.
        found = self.run_guard("| x | `internal/store/sample.go:3`, "
                               "`internal/store/sample.go:4` (at `SHA`) |\n")
        self.assertEqual(len(found), 1, found)
        self.assertNotIn("(at ", found[0])
        self.assertIn("sample.go:3", found[0])

    def test_an_unmarked_citation_after_a_pinned_one_is_read_in_the_tree(self):
        found = self.run_guard("See `internal/store/sample.go:4` (at `SHA`) and "
                               "`internal/store/sample.go:3`.\n")
        self.assertEqual(len(found), 1, found)
        self.assertNotIn("(at ", found[0])

    def test_a_pin_to_a_commit_that_does_not_exist_is_flagged(self):
        found = self.run_guard("| x | `internal/store/sample.go:3` (at `abcdef1`) |\n")
        self.assertEqual(len(found), 1, found)
        self.assertIn("no such commit", found[0])

    def test_without_history_a_pinned_citation_is_skipped(self):
        self.assertEqual(self.run_guard("| x | `internal/store/sample.go:3` (at `SHA`) |\n", git=False), [])


class AShallowCloneIsOneFindingNotOnePerPin(unittest.TestCase):
    """In a shallow clone a pin to an older commit cannot be read (iter-0234).

    CI's default checkout is one commit deep, and the guard reported each of 32 pinned citations as
    "pinned to <sha>, which has no such commit or file" — 32 false leads into the documents for one
    cause in the checkout. There the unreadable pins are one finding that names the cause and the
    remedy; the check still FAILS, since nothing was checked. In a full clone a pin to a commit that
    does not exist is still reported per citation.
    """

    CODE = "package store\n\nfunc Thing() {\n\treturn\n}\n"
    MOVED = "package store\n\n\n\nfunc Thing() {\n\treturn\n}\n"

    def run_guard(self, doc_text, depth):
        import subprocess
        with tempfile.TemporaryDirectory() as tmp:
            origin = pathlib.Path(tmp) / "origin"
            code = origin / "internal" / "store" / "sample.go"
            code.parent.mkdir(parents=True)
            git = lambda cwd, *a: subprocess.run(
                ["git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", *a],
                cwd=cwd, check=True, capture_output=True, text=True).stdout.strip()
            git(origin, "init", "-q")
            code.write_text(self.CODE, encoding="utf-8")
            git(origin, "add", ".")
            git(origin, "commit", "-q", "-m", "old")
            old = git(origin, "rev-parse", "--short=7", "HEAD")
            old_full = git(origin, "rev-parse", "HEAD")
            code.write_text(self.MOVED, encoding="utf-8")
            git(origin, "commit", "-q", "-am", "new")
            new = git(origin, "rev-parse", "--short=7", "HEAD")
            clone = pathlib.Path(tmp) / "clone"
            depth_args = ["--depth", str(depth)] if depth else []
            git(tmp, "clone", "-q", *depth_args, origin.resolve().as_uri(), str(clone))
            (clone / "docs").mkdir()
            (clone / "docs" / "runbook.md").write_text(
                doc_text.replace("OLDFULL", old_full).replace("OLD", old).replace("NEW", new),
                encoding="utf-8")
            cwd, living = os.getcwd(), cdr.LIVING
            try:
                os.chdir(clone)
                cdr.LIVING = ["docs/runbook.md"]
                return cdr.check_line_citations()
            finally:
                cdr.LIVING = living
                os.chdir(cwd)

    TWO_OLD_PINS = ("| x | `internal/store/sample.go:3` (at `OLD`) |\n"
                    "| y | `internal/store/sample.go:4` (at `OLD`) |\n")

    def test_in_a_shallow_clone_the_missing_pins_are_one_finding_naming_the_cause(self):
        found = self.run_guard(self.TWO_OLD_PINS, depth=1)
        self.assertEqual(len(found), 1, found)
        kind, msg = found[0][2], found[0][3]
        self.assertEqual(kind, "shallow-clone")
        self.assertIn("shallow clone", msg)
        self.assertIn("2 line citation(s)", msg)
        self.assertIn("git fetch --unshallow", msg)
        self.assertIn("fetch-depth: 0", msg)
        self.assertNotIn("no such commit", msg)

    def test_one_commit_spelled_short_and_full_is_counted_once(self):
        # The re-pinned specs cite c089ceea both ways (iter-0234 round 2): one commit, not two.
        found = self.run_guard("| x | `internal/store/sample.go:3` (at `OLD`) |\n"
                               "| y | `internal/store/sample.go:4` (at `OLDFULL`) |\n", depth=1)
        self.assertEqual(len(found), 1, found)
        self.assertIn("2 line citation(s)", found[0][3])
        self.assertIn("pinned to 1 commit(s)", found[0][3])

    def test_in_a_shallow_clone_a_pin_it_has_is_still_read(self):
        # Line 5 of the NEW commit is `func Thing() {`: read, and it passes.
        self.assertEqual(self.run_guard("| x | `internal/store/sample.go:5` (at `NEW`) |\n", depth=1), [])
        # Line 3 of the NEW commit is blank: still flagged as drift, not as a shallow clone.
        found = self.run_guard("| x | `internal/store/sample.go:3` (at `NEW`) |\n", depth=1)
        self.assertEqual([f[2] for f in found], ["line-cite"], found)
        self.assertIn("bare delimiter", found[0][3])

    def test_in_a_full_clone_the_same_pins_are_read(self):
        self.assertEqual(self.run_guard(self.TWO_OLD_PINS, depth=0), [])

    def test_in_a_full_clone_each_missing_pin_is_still_reported(self):
        found = self.run_guard("| x | `internal/store/sample.go:3` (at `abcdef1`) |\n"
                               "| y | `internal/store/sample.go:4` (at `abcdef2`) |\n", depth=0)
        self.assertEqual(len(found), 2, found)
        for f in found:
            self.assertEqual(f[2], "line-cite")
            self.assertIn("no such commit", f[3])


class APinMustBeInTheBranchHistory(unittest.TestCase):
    """A pin to a commit the object store has but HEAD's history does not is refused (iter-0234).

    Twelve citations were pinned to `f848602`, a commit of a branch that reached main squashed: the
    check passed in the one checkout that still held the loose object and failed in every clone,
    CI's included. A clone is only sure to have HEAD's ancestors, so a pin must name one.
    """

    CODE = "package store\n\nfunc Thing() {\n\treturn\n}\n"

    def run_guard(self, doc_text):
        import subprocess
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            git = lambda *a: subprocess.run(
                ["git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", *a],
                cwd=root, check=True, capture_output=True, text=True).stdout.strip()
            code = root / "internal" / "store" / "sample.go"
            code.parent.mkdir(parents=True)
            git("init", "-q", "-b", "main")
            code.write_text(self.CODE, encoding="utf-8")
            git("add", ".")
            git("commit", "-q", "-m", "base")
            base = git("rev-parse", "--short=7", "HEAD")
            git("checkout", "-q", "-b", "side")
            code.write_text(self.CODE + "\nfunc Side() {}\n", encoding="utf-8")
            git("commit", "-q", "-am", "side")
            side = git("rev-parse", "--short=7", "HEAD")
            git("checkout", "-q", "main")
            git("branch", "-q", "-D", "side")  # the side commit stays in the object store only
            code.write_text(self.CODE + "\nfunc Main() {}\n", encoding="utf-8")
            git("commit", "-q", "-am", "main")
            (root / "docs").mkdir()
            (root / "docs" / "runbook.md").write_text(
                doc_text.replace("BASE", base).replace("SIDE", side), encoding="utf-8")
            cwd, living = os.getcwd(), cdr.LIVING
            try:
                os.chdir(root)
                cdr.LIVING = ["docs/runbook.md"]
                return cdr.check_line_citations()
            finally:
                cdr.LIVING = living
                os.chdir(cwd)

    def test_a_pin_to_an_ancestor_of_head_passes(self):
        self.assertEqual(self.run_guard("| x | `internal/store/sample.go:3` (at `BASE`) |\n"), [])

    def test_a_pin_to_a_commit_outside_the_branch_history_is_refused(self):
        # Line 3 of the side commit is `func Thing() {`: the line is fine, the commit is not.
        found = self.run_guard("| x | `internal/store/sample.go:3` (at `SIDE`) |\n")
        self.assertEqual(len(found), 1, found)
        self.assertEqual(found[0][2], "line-cite")
        self.assertIn("not in the current branch's history", found[0][3])
        self.assertIn("re-pin", found[0][3])


class TheLivingSpecCitesNoDeadLine(unittest.TestCase):
    """The guard applied to the tree, so a future edit that reintroduces the drift fails here."""

    def test_every_line_citation_in_the_living_documents_resolves(self):
        if cdr._git_available() and cdr._shallow_clone():
            # The pinned citations cannot be read here; check-docs-references.py, which
            # `make docs-check` runs next, fails with the one finding that names the cause.
            self.skipTest("shallow clone: the pinned citations need the full history")
        self.assertEqual([m for (_, _, _, m) in cdr.check_line_citations()], [])


class ProviderAccountIdsAreAssembledFromParts(unittest.TestCase):
    """No tracked file holds a provider account identifier ("AC" + 32 hex) written out whole (iter-0222).

    Every value here is built from parts, so this file does not hold one either. A finding must name
    the file and the line and never the value: a guard that reprinted what it forbids would put it
    straight back into CI logs.
    """

    PREFIX = "A" + "C"
    HEX = "0123456789abcdef" * 2
    WHOLE = PREFIX + HEX

    def run_guard(self, files, git):
        """Lay `files` (path -> text or bytes) out in a fresh tree and run the guard there."""
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            for rel, body in files.items():
                p = root / rel
                p.parent.mkdir(parents=True, exist_ok=True)
                if isinstance(body, bytes):
                    p.write_bytes(body)
                else:
                    p.write_text(body, encoding="utf-8")
            if git:
                import subprocess
                subprocess.run(["git", "init", "-q"], cwd=root, check=True, capture_output=True)
                subprocess.run(["git", "add", "."], cwd=root, check=True, capture_output=True)
            cwd = os.getcwd()
            try:
                os.chdir(root)
                return cdr.check_provider_account_ids()
            finally:
                os.chdir(cwd)

    def lines(self, found):
        # The shape main() prints a finding in.
        return [f"{doc}:{n}  [{kind}]  {tok}" for doc, n, kind, tok in found]

    def assert_caught_without_value(self, git):
        found = self.run_guard({"internal/x/a_test.go": 'package x\n\n\nconst sid = "' + self.WHOLE + '"\n'}, git)
        self.assertEqual([(d, n) for d, n, _, _ in found], [("internal/x/a_test.go", 4)], found)
        out = "\n".join(self.lines(found))
        self.assertIn("internal/x/a_test.go:4", out)
        self.assertNotIn(self.WHOLE, out)
        self.assertNotIn(self.HEX, out)

    def test_a_whole_identifier_is_caught_by_file_and_line_not_value(self):
        self.assert_caught_without_value(git=True)

    def test_without_git_the_tree_is_walked_and_it_is_still_caught(self):
        self.assert_caught_without_value(git=False)

    def test_an_identifier_assembled_from_parts_is_not_caught(self):
        go = 'package x\n\nconst sid = "' + self.PREFIX + '" + "' + self.HEX + '"\n'
        ts = 'const SID = "' + self.PREFIX + '" + "' + self.HEX + '";\n'
        for git in (True, False):
            self.assertEqual(self.run_guard({"internal/x/a_test.go": go, "frontend/src/a.spec.ts": ts}, git), [])

    def test_the_spa_snapshot_is_not_read(self):
        files = {"internal/web/dist/assets/index.js": "var s='" + self.WHOLE + "';\n"}
        for git in (True, False):
            self.assertEqual(self.run_guard(files, git), [])

    def test_a_binary_file_is_skipped_and_non_utf8_text_is_still_read(self):
        found = self.run_guard({
            "docs/blob.png": b"\x89PNG\x00\x01" + self.WHOLE.encode(),
            "docs/latin1.txt": b"caf\xe9 " + self.WHOLE.encode() + b"\n",
        }, git=True)
        self.assertEqual([(d, n) for d, n, _, _ in found], [("docs/latin1.txt", 1)], found)

    def test_in_a_git_checkout_an_untracked_file_is_not_read(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            import subprocess
            subprocess.run(["git", "init", "-q"], cwd=root, check=True, capture_output=True)
            (root / "scratch.txt").write_text(self.WHOLE + "\n", encoding="utf-8")
            cwd = os.getcwd()
            try:
                os.chdir(root)
                self.assertEqual(cdr.check_provider_account_ids(), [])
            finally:
                os.chdir(cwd)

    def test_the_tree_holds_none(self):
        cwd = os.getcwd()
        try:
            os.chdir(os.path.dirname(HERE))
            self.assertEqual(self.lines(cdr.check_provider_account_ids()), [])
        finally:
            os.chdir(cwd)



class IterationFindingCountTest(unittest.TestCase):
    """`check_iteration_finding_counts` — an iteration's count, derived from its own table.

    The guard exists because `iter-0177`'s count drifted three times in one evening, always in a
    document and never in code: the line that opened the iteration said three, the line that closed
    it said four while leaving the opening clause standing, and the traceability head said three —
    written while the fourth finding was being fixed. `docs-check` was green over all of it, because
    a citation guard validates that what IS written resolves and cannot see a number that has
    stopped agreeing with its table.

    The third case below is the one that keeps the guard usable: a document may quote "three
    findings" about something ELSE — an older iteration, a decision record's history — and the guard
    must not fire on a sentence that does not name this iteration. A guard that cannot be lived with
    gets disabled, which is the failure mode worse than the drift.
    """

    TABLE = (
        "# iter-0177\n\n"
        "| # | Finding | Class | State |\n"
        "| --- | --- | --- | --- |\n"
        "| 0 | the mapping stopped where the work continued | docs | fixed |\n"
        "| 1 | a vocabulary closed in prose and open at the write boundary | prose vs mechanism | fixed |\n"
        "| 2 | ledger_from outranked the verdict in the fill and not the words | prose vs mechanism | fixed |\n"
        "| 3 | a count that named one thing and measured another | naming | fixed |\n"
    )

    def run_guard(self, reader_text, table=None):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            (root / "docs" / "iterations").mkdir(parents=True)
            iteration = root / "docs" / "iterations" / "iter-0177.md"
            iteration.write_text(table if table is not None else self.TABLE, encoding="utf-8")
            reader = root / "docs" / "status.md"
            reader.write_text(reader_text, encoding="utf-8")
            cwd = os.getcwd()
            try:
                os.chdir(root)
                return cdr.check_iteration_finding_counts(
                    "docs/iterations/iter-0177.md", ("docs/status.md",))
            finally:
                os.chdir(cwd)

    def test_a_reader_that_agrees_with_the_table_passes(self):
        self.assertEqual(
            self.run_guard("See [iter-0177](iterations/iter-0177.md): four findings, all fixed.\n"),
            [])

    def test_the_digit_form_agrees_too(self):
        self.assertEqual(self.run_guard("iter-0177 — 4 findings, all fixed.\n"), [])

    def test_a_reader_stating_the_stale_count_is_flagged(self):
        found = self.run_guard("iter-0177 / D-0245, three findings, all fixed.\n")
        self.assertEqual(len(found), 1, found)
        self.assertIn("says three findings", found[0])
        self.assertIn("holds 4", found[0])

    def test_the_digit_form_drifts_too(self):
        found = self.run_guard("iter-0177 — 3 findings.\n")
        self.assertEqual(len(found), 1, found)

    def test_a_count_about_something_else_is_left_alone(self):
        # The line does not name this iteration, so it is none of the guard's business: a decision
        # record quoting an older arc, or iter-0165's own sentence about three findings.
        self.assertEqual(
            self.run_guard("another argument for the shared owner these three findings kept "
                           "pointing at.\n"), [])

    def test_the_iterations_own_line_is_checked_as_well(self):
        # The first drift was INSIDE the iteration document, so the guard reads it too rather than
        # trusting the file it derives from.
        table = self.TABLE.replace("# iter-0177\n", "# iter-0177 — three findings\n")
        found = self.run_guard("iter-0177: four findings.\n", table=table)
        self.assertTrue(any("iter-0177.md says three findings" in m for m in found), found)

    def test_a_report_with_no_findings_table_is_silent(self):
        # THIS ASSERTION CHANGED with F4, and the trade is worth stating rather than discovering.
        #
        # It used to require a complaint here: a stated count with no rows to derive it from. That
        # was written when the guard ran against two named iterations, both of which carry a
        # findings table. Deriving the SET from the directory applied it to every report, and most
        # of them use a different shape and are IMMUTABLE — so the complaint could not be answered
        # by anyone, which is the state in which a reader learns to skip a guard.
        #
        # What was bought: every report carrying a table is now compared, where two were. What was
        # given up: a report that states a count and has no table is no longer told to grow one.
        found = self.run_guard("iter-0177: four findings.\n", table="# iter-0177\n\nno table here\n")
        self.assertEqual(found, [])

class FindingCountCountsFindings(unittest.TestCase):
    """"N findings TABLE" is a count of tables, and the guard must not read it as a count of
    findings — it reported the very sentence explaining how it derives its number."""

    def _iteration(self, rows, reader_line):
        d = tempfile.mkdtemp()
        it = os.path.join(d, "iter-0999.md")
        pathlib.Path(it).write_text("# iter-0999\n\n" + rows + "\n")
        rd = os.path.join(d, "reader.md")
        pathlib.Path(rd).write_text(reader_line + "\n")
        return cdr.check_iteration_finding_counts(it, (rd,))

    def test_a_findings_table_is_not_a_finding_count(self):
        rows = "| 1 | a |\n| 2 | b |"
        self.assertEqual(
            self._iteration(rows, "iter-0999 keeps one findings table and not two."), [])

    def test_a_real_drift_is_still_caught(self):
        rows = "| 1 | a |\n| 2 | b |"
        msgs = self._iteration(rows, "iter-0999 recorded five findings.")
        self.assertEqual(len(msgs), 1, msgs)
        self.assertIn("five findings", msgs[0])


class StatusSuiteCountsAreAnchored(unittest.TestCase):
    """A suite size in the LIVE status may be stated only with the tree it was measured on."""

    def _check(self, text):
        d = tempfile.mkdtemp()
        path = os.path.join(d, "status.md")
        pathlib.Path(path).write_text(text + "\n")
        return cdr.check_status_counts_are_anchored(path)

    def test_an_unanchored_suite_size_is_refused(self):
        msgs = self._check("The frontend suite is 661 tests / 53 files and green.")
        self.assertEqual(len(msgs), 1, msgs)
        self.assertIn("661 tests / 53 files", msgs[0])

    def test_a_dated_measurement_is_a_fact_and_is_allowed(self):
        self.assertEqual(
            self._check("**591 tests / 50 files** as measured on that closing tree, 2026-09-03."), [])

    def test_a_commit_anchored_measurement_is_allowed(self):
        self.assertEqual(self._check("666 tests over 54 files on `49b73d9`."), [])

    def test_a_per_file_figure_is_not_a_suite_size(self):
        # "24 tests in `wallclock.spec.ts`" is a different claim and legitimately historical;
        # flagging it would fire on dozens of closed iterations and teach a reader to skip this.
        self.assertEqual(self._check("14 tests in `wallclock.spec.ts` cover the mechanism."), [])

    def test_a_date_in_another_sentence_does_not_anchor_it(self):
        msgs = self._check("Closed 2026-09-03. The suite is 661 tests / 53 files.")
        self.assertEqual(len(msgs), 1, msgs)


class EveryGuardIsActuallyReached(unittest.TestCase):
    """The guards are WIRED, not merely defined.

    `check_fr032_drain_surfaces`, `check_fr032_transport_matrix` and
    `check_fr032_carrier_gate_contract` were indented INTO the body of
    `for msg in check_iteration_finding_counts():`, so they ran only when that guard FAILED — that
    is, never, because it was green. Their own fixture tests passed throughout, because a fixture
    test calls the function directly; the success line of the checker named all three by name. The
    same class as a builder that is defined, documented and never called.

    So this asserts EXECUTION rather than definition: every `check_*` in the module is wrapped in a
    proxy that records it and calls through, `check_enumerations()` is run against the real tree,
    and any guard the run never reached is reported by name.
    """

    def test_the_entry_point_reaches_every_guard(self):
        os.chdir(os.path.dirname(HERE))
        names = [n for n in dir(cdr)
                 if n.startswith("check_") and callable(getattr(cdr, n))
                 and n != "check_enumerations"]
        self.assertGreater(len(names), 5, "the scan found almost no guards; it is looking wrong")
        seen = set()
        originals = {}

        def proxy(name, fn):
            def wrapped(*a, **kw):
                seen.add(name)
                return fn(*a, **kw)
            return wrapped

        for n in names:
            originals[n] = getattr(cdr, n)
            setattr(cdr, n, proxy(n, originals[n]))
        # The ENTRY POINT, not one of its halves: `main()` is what `make docs-check` runs, and
        # "wired" means reachable from there. Running `check_enumerations()` alone would have
        # declared nine guards dead that `main` reaches by another route.
        buf = io.StringIO()
        try:
            with contextlib.redirect_stdout(buf):
                cdr.main()
        finally:
            for n, fn in originals.items():
                setattr(cdr, n, fn)

        missing = sorted(set(names) - seen)
        self.assertEqual(
            missing, [],
            "guards defined and never reached by main(): " + ", ".join(missing),
        )


class ArchitectureSemanticGuards(unittest.TestCase):
    """The architecture claims that drifted in Wave 1 are checked as claim shapes, not prose style."""

    def test_every_bare_agent_route_is_rejected(self):
        for suffix in cdr.ARCHITECTURE_AGENT_ROUTES:
            found = cdr.architecture_route_findings(f"/agent/{suffix}")
            self.assertEqual(len(found), 1, (suffix, found))
            self.assertIn(f"/agent/{suffix}", found[0])

    def test_versioned_agent_routes_are_accepted(self):
        text = (
            "GET /api/v1/agent/jobs, POST /api/v1/agent/results, "
            "POST /api/v1/agent/backfill, POST /api/v1/agent/heartbeat"
        )
        self.assertEqual(cdr.architecture_route_findings(text), [])

    def test_universal_daily_partition_claim_is_rejected(self):
        old = "Table `heartbeats` is daily RANGE-partitioned by ts."
        found = cdr.architecture_storage_findings(old)
        self.assertTrue(any("universal" in message for message in found), found)

    def test_adaptive_storage_vocabulary_is_required(self):
        current = (
            "TimescaleDB hypertable uses chunks and drop_chunks; plain PostgreSQL uses "
            "daily partitions and a DEFAULT partition with manual retention."
        )
        self.assertEqual(cdr.architecture_storage_findings(current), [])

    def test_retired_heartbeat_erd_fields_are_rejected(self):
        old = """heartbeats {\n  timestamptz ts PK\n  bigint up_count\n  bigint total_count\n}"""
        found = cdr.architecture_erd_findings(old)
        self.assertEqual(len(found), 3, found)

    def test_simplified_queue_diagram_must_not_be_called_exact(self):
        old = "The exact queue topology is checks.jobs.core and checks.results."
        found = cdr.architecture_queue_findings(old)
        self.assertEqual(len(found), 1, found)
        self.assertIn("checks.jobs.<region>", found[0])

    def test_exact_queue_claim_requires_every_current_family(self):
        names = cdr.ARCHITECTURE_QUEUE_NAMES
        incomplete = "exact queue topology: " + " ".join(name for name in names if name != "checks.canary.v3.<kind>@<version>.<region>")
        found = cdr.architecture_queue_findings(incomplete)
        self.assertEqual(len(found), 1, found)
        self.assertIn("checks.canary.v3", found[0])
        complete = "exact queue topology: " + " ".join(names)
        self.assertEqual(cdr.architecture_queue_findings(complete), [])

    def test_current_architecture_claims_pass_all_semantic_guards(self):
        with open("docs/architecture.md", encoding="utf-8") as fh:
            self.assertEqual(cdr.architecture_semantic_findings(fh.read()), [])


if __name__ == "__main__":
    unittest.main()
