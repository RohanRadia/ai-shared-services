package fit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Round 108 (Architect r107 option (c), migration 057). Static half of Security Reviewer
// SA-RPT-108 r108-c; test names map 1:1 to its acceptance criteria.

// r108Lit is one SQL string in production code that names person_id. A
// concatenation of string literals and same-file string constants counts as
// one literal (GetThread + canonicalJoin).
type r108Lit struct {
	key, sql string
}

var (
	r108PersonID = regexp.MustCompile(`\bperson_id\b`)
	r108Docs     = regexp.MustCompile(`\bdocuments\b|\bd\.person_id\b`)
	r108Resolver = regexp.MustCompile(`\bperson_merge_(aliases|canonical)\(`)
	// A person filter on documents that ignores the merge ledger.
	r108Bare = regexp.MustCompile(`person_id\s*=\s*(\$\d|i\.person_id|ANY\s*\(\s*\$\d)`)
)

func r108Literals(t *testing.T) []r108Lit {
	t.Helper()
	base := root(t)
	var out []r108Lit
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.Walk(filepath.Join(base, dir), func(p string, fi os.FileInfo, err error) error {
			if err != nil || fi.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			fs := token.NewFileSet()
			f, err := parser.ParseFile(fs, p, nil, 0)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(base, p)
			consts := map[string]string{}
			for _, d := range f.Decls {
				if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.CONST {
					for _, s := range g.Specs {
						v := s.(*ast.ValueSpec)
						for i, n := range v.Names {
							if i < len(v.Values) {
								if b, ok := v.Values[i].(*ast.BasicLit); ok && b.Kind == token.STRING {
									consts[n.Name], _ = strconv.Unquote(b.Value)
								}
							}
						}
					}
				}
			}
			var fold func(e ast.Expr) (string, bool)
			fold = func(e ast.Expr) (string, bool) {
				switch x := e.(type) {
				case *ast.BasicLit:
					if x.Kind != token.STRING {
						return "", false
					}
					s, err := strconv.Unquote(x.Value)
					return s, err == nil
				case *ast.Ident:
					s, ok := consts[x.Name]
					return s, ok
				case *ast.BinaryExpr:
					if x.Op != token.ADD {
						return "", false
					}
					l, ok1 := fold(x.X)
					r, ok2 := fold(x.Y)
					return l + r, ok1 && ok2
				case *ast.ParenExpr:
					return fold(x.X)
				}
				return "", false
			}
			for _, d := range f.Decls {
				name := ""
				switch x := d.(type) {
				case *ast.FuncDecl:
					name = x.Name.Name
				case *ast.GenDecl:
					for _, s := range x.Specs {
						if v, ok := s.(*ast.ValueSpec); ok {
							name = v.Names[0].Name
						}
					}
				}
				ast.Inspect(d, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.Field:
						if x.Tag != nil { // struct tags are JSON names, not SQL
							return false
						}
					case *ast.BinaryExpr, *ast.BasicLit:
						s, ok := fold(x.(ast.Expr))
						if !ok {
							return true
						}
						if r108PersonID.MatchString(s) {
							out = append(out, r108Lit{key: rel + ":" + name, sql: s})
						}
						return false
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// SA-RPT-108 AC3: every production SQL string that names person_id is
// inventoried and classified. resolver: each string in it that reads
// documents goes through person_merge_aliases / person_merge_canonical and
// none has a bare person filter. write-time: identity lookups and the
// document upsert in Finish (the person is stamped once, at processing).
// merge-unmerge: tryMerge and unmergeTx, which are the ledger itself.
// non-document: people/identities/audit only, never documents. A new string
// (or a new function) fails until it is classified here.
func TestR108AC3PersonIDInventory(t *testing.T) {
	type entry struct {
		class       string
		docs, total int
	}
	allow := map[string]entry{
		// resolver: the read and erasure paths.
		"internal/store/search.go:searchSQL":             {"resolver", 1, 1},
		"internal/store/search.go:searchByPersonSQL":     {"resolver", 1, 1},
		"internal/store/search.go:listRecent":            {"resolver", 1, 1},
		"internal/store/search.go:listRecentByPersonSQL": {"resolver", 1, 1},
		"internal/store/search.go:GetThread":             {"resolver", 1, 1},
		"internal/store/search.go:getThreadByToken":      {"resolver", 1, 1},
		"internal/store/search.go:getDocument":           {"resolver", 1, 1},
		"internal/store/search.go:canonicalJoin":         {"resolver", 0, 1},
		"internal/store/purge.go:purgeTx":                {"resolver", 1, 1},
		"internal/store/purge.go:deleteIdentities":       {"resolver", 2, 5},
		"internal/store/purge.go:rehomeDeferred":         {"resolver", 1, 1},
		"internal/store/wa_resolve.go:ResolveWAPerson":   {"resolver", 1, 1}, // BUI-34: alias-closed 1:1 WhatsApp chat resolution
		// write-time
		"internal/store/documents.go:Finish":       {"write-time", 1, 2},
		"internal/store/documents.go:linkIdentity": {"write-time", 0, 3},
		"internal/store/join.go:lookupIdentity":    {"write-time", 0, 1},
		"internal/store/join.go:joinSender":        {"write-time", 0, 1},
		"internal/store/join.go:claimDerivedPhone": {"write-time", 0, 1},
		// merge-unmerge
		"internal/store/join.go:tryMerge":          {"merge-unmerge", 3, 6},
		"internal/store/owner_people.go:unmergeTx": {"merge-unmerge", 2, 5},
		// non-document
		"internal/mcp/draft.go:registerDrafts":                 {"non-document", 0, 1}, // BUI-34: tool description naming recipient.person_id
		"internal/mcp/server.go:resolvePerson":                 {"non-document", 0, 1},
		"internal/mcp/wa_resolve.go:resolveWARecipient":        {"non-document", 0, 1}, // BUI-34: selector kind label "person_id"
		"internal/store/owner_people.go:ConfirmIdentity":       {"non-document", 0, 2},
		"internal/store/owner_people.go:UnconfirmIdentityByID": {"non-document", 0, 2},
		"internal/store/owner_people.go:PersonViews":           {"non-document", 0, 1},
		"internal/store/owner_people.go:ListUnconfirmed":       {"non-document", 0, 1},
		"internal/store/purge.go:eraseMergeArtifacts":          {"non-document", 0, 1},
		"internal/store/purge.go:counterpartOf":                {"non-document", 0, 1},
		"internal/store/purge.go:deleteEmptyPeople":            {"non-document", 0, 2},
		"internal/store/tasks.go:FindPerson":                   {"non-document", 0, 1},
		"internal/store/tasks.go:IdentityDisplayName":          {"non-document", 0, 1}, // BUI-28 r11 D4: display name for the owner-words result
	}
	got := map[string]*entry{}
	for _, l := range r108Literals(t) {
		e, ok := allow[l.key]
		if !ok {
			t.Errorf("%s: unclassified SQL naming person_id: %.120q", l.key, strings.Join(strings.Fields(l.sql), " "))
			continue
		}
		g := got[l.key]
		if g == nil {
			g = &entry{class: e.class}
			got[l.key] = g
		}
		g.total++
		docs := r108Docs.MatchString(l.sql)
		if docs {
			g.docs++
		}
		switch e.class {
		case "resolver":
			if (docs || l.key == "internal/store/search.go:canonicalJoin") && !r108Resolver.MatchString(l.sql) {
				t.Errorf("%s: a document read without person_merge_aliases/person_merge_canonical", l.key)
			}
			if docs && r108Bare.MatchString(l.sql) {
				t.Errorf("%s: bare person filter on documents: %q", l.key, r108Bare.FindString(l.sql))
			}
		case "non-document":
			if docs {
				t.Errorf("%s: classified non-document but reads documents", l.key)
			}
		}
	}
	var keys []string
	for k := range allow {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		want := allow[k]
		g := got[k]
		if g == nil {
			t.Errorf("%s: inventory entry is stale (no SQL found); remove or reclassify it", k)
			continue
		}
		if g.docs != want.docs || g.total != want.total {
			t.Errorf("%s: %d strings (%d on documents), inventory says %d (%d): review and reclassify", k, g.total, g.docs, want.total, want.docs)
		}
	}
	// Approval and send drafting do not filter documents by person: draft.go
	// marks person_id unsupported. A path that adds it must use the resolver.
	if d := read(t, "internal/mcp/draft.go"); !strings.Contains(d, `jsonschema:"not supported in this release"`) {
		t.Error("draft.go person_id is no longer marked unsupported: route it through person_merge_aliases")
	}
	// MCP render and the sender object consume the person the store
	// projected (canonical); they never look a person up from a document id.
	srv := read(t, "internal/mcp/server.go")
	if !strings.Contains(srv, "ids = append(ids, *d.PersonID)") || !strings.Contains(srv, "s.Store.PersonViews(ctx, ids)") {
		t.Error("render must build PersonViews from the projected Document.PersonID")
	}
}

// SA-RPT-108 AC3: the read and erasure filters use the closure (pass 1 shape).
func TestR108AC3PersonFiltersUseTheAliasClosure(t *testing.T) {
	search := read(t, "internal/store/search.go")
	purge := read(t, "internal/store/purge.go")
	bare := regexp.MustCompile(`person_id\s*=\s*(\$\d|i\.person_id)`)
	for name, src := range map[string]string{"search.go": search, "purge.go": purge} {
		for _, line := range strings.Split(src, "\n") {
			if bare.MatchString(line) {
				t.Errorf("%s: bare person filter %q: use person_merge_aliases (Store.PersonAliases)", name, strings.TrimSpace(line))
			}
		}
	}
	for _, want := range []string{
		// BUI-25: the person-filtered search resolves the alias set once and
		// filters by equality per alias (searchByPersonSQL).
		"SELECT unnest(person_merge_aliases($3::uuid)) AS pid",
		"AND d.person_id IN (SELECT pid FROM al)",
		"AND d.person_id = al.pid",
		"FROM unnest(person_merge_aliases($2::uuid)) AS a(pid)",
		"WHERE person_id = a.pid",
		"person_merge_canonical(d.person_id), d.metadata",
		"person_merge_canonical(d.person_id)",
		"person_merge_canonical(person_id)",
		"person_merge_canonical(pid)",
	} {
		if !strings.Contains(search, want) {
			t.Errorf("search.go lost %q", want)
		}
	}
	if n := len(regexp.MustCompile(`[^(]person_id, (?:[dt]\.)?metadata, (?:0::float8|f\.score)`).FindAllString(search, -1)); n != 0 {
		t.Errorf("search.go projects a stored person_id %d time(s); project person_merge_canonical", n)
	}
	if strings.Count(purge, "person_merge_aliases(i.person_id)") != 2 {
		t.Error("purge.go: the deleted-mail and source+older-than identity steps must test the alias set")
	}
	if n := strings.Count(purge, "DELETE FROM people"); n != 1 {
		t.Errorf("purge.go has %d DELETE FROM people; only deleteEmptyPeople may delete people", n)
	}
	fn := purge[strings.Index(purge, "func deleteEmptyPeople"):]
	fn = fn[:strings.Index(fn, "\n}\n")]
	if !strings.Contains(fn, "rehomeDeferred(ctx, tx, doomed, doomed)") ||
		strings.Index(fn, "rehomeDeferred") > strings.Index(fn, "DELETE FROM people") {
		t.Error("deleteEmptyPeople must re-home deferred documents before the delete")
	}
}

// SA-RPT-108 AC2: resolution is never cached in Go across statements. The
// functions are STABLE (the calling query's snapshot) and called inside the
// read's own SQL; Store.PersonAliases has no production caller.
func TestR108AC2NoAliasCacheOutsideTheStatement(t *testing.T) {
	sql := read(t, "migrations/057_person_merge_aliases.sql")
	if n := strings.Count(sql, "LANGUAGE plpgsql STABLE PARALLEL SAFE SECURITY DEFINER\n"); n != 3 {
		t.Errorf("057 has %d STABLE definer functions, want 3", n)
	}
	for _, idx := range []string{
		"CREATE INDEX person_merges_open_from_idx ON person_merges (from_person, created_at, id) WHERE undone_at IS NULL;",
		"CREATE INDEX person_merges_open_into_idx ON person_merges (into_person) WHERE undone_at IS NULL;",
	} {
		if !strings.Contains(sql, idx) {
			t.Errorf("057 lost %q", idx)
		}
	}
	callers := regexp.MustCompile(`\.PersonAliases\(`)
	base := root(t)
	for _, dir := range []string{"internal", "cmd"} {
		_ = filepath.Walk(filepath.Join(base, dir), func(p string, fi os.FileInfo, err error) error {
			if err != nil || fi.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			b, _ := os.ReadFile(p)
			if callers.Match(b) {
				rel, _ := filepath.Rel(base, p)
				t.Errorf("%s calls Store.PersonAliases: resolve inside the statement instead (AC2)", rel)
			}
			return nil
		})
	}
}

// SA-RPT-108 AC5: attachment staging (MS-08c) is not person-keyed, so a
// person purge has nothing to delete there; and PRIVACY.md records the
// backup residual for merged-person erasure.
func TestR108AC5AttachmentStagingIsNotPersonKeyedAndBackupsAreDocumented(t *testing.T) {
	base := root(t)
	var files []string
	for _, g := range []string{"internal/attach/*.go", "internal/attachgcs/*.go", "cmd/context/attach_stage.go", "migrations/055_*.sql"} {
		m, _ := filepath.Glob(filepath.Join(base, g))
		files = append(files, m...)
	}
	if len(files) < 4 {
		t.Fatalf("attachment sources not found: %v", files)
	}
	person := regexp.MustCompile(`(?i)person|identities|identity_id`) // not GENERATED ... AS IDENTITY
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		if person.Match(b) {
			rel, _ := filepath.Rel(base, f)
			t.Errorf("%s mentions a person or identity: a person purge would have to cover it", rel)
		}
	}
	priv := read(t, "docs/PRIVACY.md")
	if !strings.Contains(priv, "Merged people (Round 108)") || !strings.Contains(priv, "backups keep the pre-erase rows") {
		t.Error("PRIVACY.md must record the Round 108 merged-person erasure and its backup residual")
	}
}

// SA-RPT-108 AC6: ids-only definers with an explicit grant list and no table
// grant; nothing else in the file grants anything.
func TestR108AC6MigrationGrantsAreExecuteOnly(t *testing.T) {
	sql := read(t, "migrations/057_person_merge_aliases.sql")
	for _, want := range []string{
		"CREATE FUNCTION person_merge_canonical(p uuid) RETURNS uuid\n",
		"CREATE FUNCTION person_merge_aliases(p uuid) RETURNS uuid[]\n",
		"CREATE FUNCTION person_merge_path(p uuid) RETURNS uuid[]\n",
		"REVOKE ALL ON FUNCTION person_merge_canonical(uuid) FROM PUBLIC;",
		"REVOKE ALL ON FUNCTION person_merge_aliases(uuid) FROM PUBLIC;",
		"REVOKE ALL ON FUNCTION person_merge_path(uuid) FROM PUBLIC;",
		"'person_merge_aliases: alias set exceeds cap'",
		"'person_merge_path: merge chain exceeds depth 32'",
		"'person_merge_aliases: merge chain exceeds depth 32'",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("057 lost %q", want)
		}
	}
	if n := strings.Count(sql, "SET search_path = pg_catalog, public, pg_temp"); n != 3 {
		t.Errorf("057 pins search_path on %d functions, want 3", n)
	}
	grants := regexp.MustCompile(`(?m)^GRANT .*$`).FindAllString(sql, -1)
	want := []string{
		"GRANT EXECUTE ON FUNCTION person_merge_path(uuid) TO context_retention;",
		"GRANT EXECUTE ON FUNCTION person_merge_canonical(uuid) TO context_mcp, context_processor, context_retention, context_owner;",
		"GRANT EXECUTE ON FUNCTION person_merge_aliases(uuid) TO context_mcp, context_processor, context_retention, context_owner;",
	}
	if strings.Join(grants, "\n") != strings.Join(want, "\n") {
		t.Errorf("057 grants changed:\n%s", strings.Join(grants, "\n"))
	}
	for _, banned := range []string{"UPDATE documents", "ON TABLE", "CREATE TABLE", "ALTER TABLE", "RECURSIVE walk"} {
		if strings.Contains(sql, banned) {
			t.Errorf("057 must not contain %q", banned)
		}
	}
	// The one recursive scan is cut at cap + 1 rows.
	if !strings.Contains(sql, "FROM (SELECT person, depth FROM up LIMIT 513) s") {
		t.Error("the alias scan must stop at cap + 1 rows")
	}
}

// SA-RPT-108 AC7: no new secret, IAM, firewall, metadata key, role or
// send/enable path. 057 is only the three functions, two indexes and the
// EXECUTE grants to roles that already exist; the function bodies only read;
// the changed Go files import nothing that sends or reads secrets; nothing
// under infra/, .github/ or scripts/ mentions the change; and, where git and
// main are available, those trees are unchanged against the merge base.
func TestR108AC7NoAuthorizationSurfaceAdded(t *testing.T) {
	raw := read(t, "migrations/057_person_merge_aliases.sql")
	var lines []string
	for _, l := range strings.Split(raw, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "--") {
			lines = append(lines, l)
		}
	}
	body := regexp.MustCompile(`(?s)AS \$\$.*?\$\$;`)
	sql := strings.Join(lines, "\n")
	for _, b := range body.FindAllString(sql, -1) {
		for _, w := range []string{"INSERT", "UPDATE", "DELETE", "TRUNCATE", "EXECUTE format", "EXECUTE '", "pg_notify", "outbox", "send_audit", "dblink", "COPY"} {
			if strings.Contains(b, w) {
				t.Errorf("057 function body contains %q: the functions only read person_merges", w)
			}
		}
	}
	stmts := strings.Split(body.ReplaceAllString(sql, "AS BODY;"), ";")
	roles := `(context_mcp|context_processor|context_retention|context_owner)`
	ok := []*regexp.Regexp{
		regexp.MustCompile(`^CREATE INDEX person_merges_open_(from|into)_idx ON person_merges \([a-z_, ]+\) WHERE undone_at IS NULL$`),
		regexp.MustCompile(`^CREATE FUNCTION person_merge_(path|canonical|aliases)\(p uuid\) RETURNS uuid(\[\])?\s+LANGUAGE plpgsql STABLE PARALLEL SAFE SECURITY DEFINER\s+SET search_path = pg_catalog, public, pg_temp\s+AS BODY$`),
		regexp.MustCompile(`^REVOKE ALL ON FUNCTION person_merge_(path|canonical|aliases)\(uuid\) FROM PUBLIC$`),
		regexp.MustCompile(`^GRANT EXECUTE ON FUNCTION person_merge_(path|canonical|aliases)\(uuid\) TO ` + roles + `(, ` + roles + `)*$`),
		regexp.MustCompile(`^ALTER FUNCTION person_merge_(path|canonical|aliases)\(uuid\) OWNER TO context_migrator$`),
	}
	for _, s := range stmts {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		matched := false
		for _, r := range ok {
			if r.MatchString(s) {
				matched = true
			}
		}
		if !matched {
			t.Errorf("057 statement outside the reviewed shape: %q", s)
		}
	}
	earlier := ""
	ms, _ := filepath.Glob(filepath.Join(root(t), "migrations", "0[0-5]*.sql"))
	for _, m := range ms {
		if !strings.Contains(m, "057_") {
			b, _ := os.ReadFile(m)
			earlier += string(b)
		}
	}
	for _, r := range []string{"context_mcp", "context_processor", "context_retention", "context_owner", "context_migrator"} {
		if !strings.Contains(earlier, "CREATE ROLE "+r) && !strings.Contains(earlier, "'"+r+"'") {
			t.Errorf("%s is not an existing role", r)
		}
	}

	banned := []string{"smtpsend", "maildispatch", "wadispatch", "internal/approval", "whatsmeow", "gcpsecret", "net/smtp", "os/exec", "net/http"}
	for _, f := range []string{"internal/store/search.go", "internal/store/purge.go"} {
		fs := token.NewFileSet()
		pf, err := parser.ParseFile(fs, filepath.Join(root(t), f), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, im := range pf.Imports {
			for _, b := range banned {
				if strings.Contains(im.Path.Value, b) {
					t.Errorf("%s imports %s", f, im.Path.Value)
				}
			}
		}
		if strings.Contains(read(t, f), "os.Getenv") {
			t.Errorf("%s reads an environment variable", f)
		}
	}

	base := root(t)
	for _, dir := range []string{"infra", ".github", "scripts"} {
		_ = filepath.Walk(filepath.Join(base, dir), func(p string, fi os.FileInfo, err error) error {
			if err != nil || fi.IsDir() {
				return nil
			}
			b, _ := os.ReadFile(p)
			if strings.Contains(string(b), "person_merge") || strings.Contains(string(b), "057_person") {
				rel, _ := filepath.Rel(base, p)
				t.Errorf("%s mentions the Round 108 change", rel)
			}
			return nil
		})
	}
	var err error
	if _, err = exec.LookPath("git"); err != nil {
		t.Log("git not available: skipping the merge-base comparison")
		return
	}
	// Round 108 landed as one squash commit (#107). Compare that commit with
	// its parent, not HEAD with the merge-base: the merge-base form failed
	// every later branch that legitimately changes infra/ (BUI-24), while
	// asserting nothing more about Round 108 itself.
	const r108Parent, r108Commit = "797d72802be5efe022aee70cc60069a21892e274", "588e5b149566ad55711c523c3fb8de2abf7732a2"
	for _, c := range []string{r108Parent, r108Commit} {
		if err = exec.Command("git", "-C", base, "cat-file", "-e", c+"^{commit}").Run(); err != nil {
			t.Log("Round 108 commits not in this clone: skipping the commit comparison")
			return
		}
	}
	out, err := exec.Command("git", "-C", base, "diff", "--name-only", r108Parent, r108Commit, "--", "infra", ".github", "scripts").Output()
	if err != nil {
		t.Logf("git diff failed: %v", err)
		return
	}
	if s := strings.TrimSpace(string(out)); s != "" {
		t.Errorf("Round 108 must not change infra/, .github/ or scripts/; changed:\n%s", s)
	}
}
