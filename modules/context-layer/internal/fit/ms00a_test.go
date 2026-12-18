package fit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// FF-MS-06 (MS-00a, C-00a-5), static half: the code that handles WhatsApp
// sender identity must not pass a JID, phone number, push name or address-book
// name to a logger or into an error. The runtime half is
// internal/identityjoin TestAC14NoIdentifiersInLogsOrErrors.
//
// For every slog/log call and every fmt.Errorf / errors.New in the files below,
// no argument may mention an identifier whose name says it holds one.
func TestMS00aNoIdentifiersInLogCallsOrErrors(t *testing.T) {
	// Every non-test .go file in the packages that touch sender identity, so a
	// new file cannot escape the scan (50-r1 F07). Names are matched by the
	// pattern below; generic names that are not identifiers carry a reviewed
	// exemption.
	files := globGo(t, "internal/store", "internal/mcp", "internal/waid", "internal/bridge", "internal/normalize", "cmd/context")
	sensitive := regexp.MustCompile(`(?i)(jid|lid|phone|e164|push|^sender$|sender(value|alt|pn|kind)|contactname|display|handle|^value$|^v$|^pn$|^alt$|^name$|^names$)`)
	sinks := map[string]bool{
		"slog.Debug": true, "slog.Info": true, "slog.Warn": true, "slog.Error": true, "slog.Log": true,
		"log.Printf": true, "log.Println": true, "log.Fatalf": true, "fmt.Errorf": true, "errors.New": true,
		"fmt.Printf": true, "fmt.Println": true, "fmt.Fprintf": true, "fmt.Fprintln": true,
	}
	// Reviewed: these identifiers match the pattern but hold no personal data.
	// An MCP client's registry name, a whatsmeow event variable (only the
	// logout reason code is logged), a source's name, and a proposal id.
	exempt := map[string]bool{
		"internal/mcp/auth.go:name": true, "internal/mcp/server.go:name": true,
		"internal/bridge/run.go:v": true, "cmd/context/commands.go:Name": true,
		"cmd/context/tidyup.go:ProposalID": true,
	}
	for _, rel := range files {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, filepath.Join(root(t), rel), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || !sinks[pkg.Name+"."+sel.Sel.Name] {
				return true
			}
			for _, arg := range call.Args {
				ast.Inspect(arg, func(m ast.Node) bool {
					id, ok := m.(*ast.Ident)
					if ok && sensitive.MatchString(id.Name) && !exempt[rel+":"+id.Name] {
						t.Errorf("%s:%d: %s.%s is passed %q, which names a JID, number or name; log ids and codes only",
							rel, fset.Position(id.Pos()).Line, pkg.Name, sel.Sel.Name, id.Name)
					}
					return true
				})
			}
			return true
		})
	}
}

// The owner-only operations are not MCP tools: no token, however scoped, can
// reach un-merge, confirm or the backfill (C-00a-3).
func TestMS00aOwnerOperationsAreNotMCPTools(t *testing.T) {
	// Glob the whole package, so a new file cannot escape the check (50-r1 S2).
	files, err := filepath.Glob(filepath.Join(root(t), "internal/mcp/*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("glob internal/mcp: %v (%d files)", err, len(files))
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		rel, _ := filepath.Rel(root(t), f)
		src := read(t, rel)
		// BUI-28 r13 (SA-RPT-129 F-3): the display-only name_source value is
		// "identity_confirmed", so no "owner_confirm" exemption is needed in internal/mcp.
		for _, bad := range []string{"UnmergePeople", "UnmergeBulk", "ConfirmIdentity", "BackfillSenderJoins", "ListMerges", "RunBackfill", "ListUnconfirmed", "people_unmerge", "people_confirm", "unmerge", "owner_confirm"} {
			if strings.Contains(src, bad) {
				t.Errorf("%s mentions %s: owner-only identity operations must stay out of the MCP package", rel, bad)
			}
		}
		for _, name := range []string{"unmerge", "confirm_identity", "merge_people", "backfill"} {
			if strings.Contains(src, `"`+name) {
				t.Errorf("%s registers a %s tool", rel, name)
			}
		}
	}
}

// 50-r1 S3: class A is decided by Store.ClassAEligibleIdentity only. The
// identity-level confirmed flag (the owner's own e-mail addresses, and
// owner-confirmed WhatsApp rows) is not class A, so no code outside the two
// store files below may read identities.confirmed, and FindPerson (which
// returns it) may only be called by the resolve_person tool. MS-02 policy must
// call ClassAEligibleIdentity, never confirmed and never person_id.
func TestMS00aNothingReadsConfirmedForEligibility(t *testing.T) {
	confirmed := regexp.MustCompile(`(^|[^_a-z])confirmed\b`)
	allowed := map[string]bool{
		"internal/store/owner_people.go": true,
		"internal/store/tasks.go":        true, // FindPerson, resolve_person only
		"internal/store/documents.go":    true, // writes confirmed for owner addresses
		"internal/store/join.go":         true, // inserts the unconfirmed derived phone row
	}
	var found []string
	for _, dir := range []string{"internal", "cmd"} {
		_ = filepath.Walk(filepath.Join(root(t), dir), func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root(t), path)
			if allowed[rel] {
				return nil
			}
			fset := token.NewFileSet()
			f, perr := parser.ParseFile(fset, path, nil, 0)
			if perr != nil {
				t.Fatal(perr)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING && confirmed.MatchString(lit.Value) &&
					strings.Contains(strings.ToLower(lit.Value), "identities") {
					found = append(found, rel)
				}
				return true
			})
			return nil
		})
	}
	for _, rel := range found {
		t.Errorf("%s reads identities.confirmed: use Store.ClassAEligibleIdentity for class A (50-r1 S3)", rel)
	}
	// FindPerson: only the resolve_person tool (and tests) may call it.
	_ = filepath.Walk(filepath.Join(root(t), "internal"), func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root(t), path)
		if rel != "internal/store/tasks.go" && rel != "internal/mcp/server.go" && strings.Contains(read(t, rel), ".FindPerson(") {
			t.Errorf("%s calls FindPerson, which returns the identity-level confirmed flag", rel)
		}
		return nil
	})
	if !strings.Contains(read(t, "internal/mcp/server.go"), "identity-level; not class A") {
		t.Error("resolve_person description must say the confirmed flag is identity-level and not class A")
	}
}

// C-00a-1: the only writer of identities.owner_confirmed_at is the owner
// confirm path, and the processor has no grant on that column.
func TestMS00aOwnerConfirmedIsWrittenByOneFunction(t *testing.T) {
	// Every non-test file in internal/ and cmd/, not a list (50-r1 F07): only
	// owner_people.go (ConfirmIdentity, the un-merge, ClassAEligibleIdentity),
	// purge.go (a comment: the erasure split does not touch it), and a read-only
	// SELECT in tasks.go:IdentityDisplayName (BUI-28 r12, SA-RPT-128 S2) may name it.
	var all []string
	_ = filepath.Walk(filepath.Join(root(t), "internal"), func(p string, i os.FileInfo, err error) error {
		if err == nil && !i.IsDir() && strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
			rel, _ := filepath.Rel(root(t), p)
			all = append(all, rel)
		}
		return nil
	})
	all = append(all, globGo(t, "cmd/context")...)
	writeSQL := regexp.MustCompile(`(?i)\b(update|insert|delete|set)\b`)
	for _, rel := range all {
		if rel == "internal/store/owner_people.go" || rel == "internal/store/purge.go" {
			continue
		}
		if rel == "internal/store/tasks.go" {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, filepath.Join(root(t), rel), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			inIDName := map[*ast.BasicLit]bool{}
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Name.Name != "IdentityDisplayName" {
					continue
				}
				ast.Inspect(fn, func(n ast.Node) bool {
					if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						inIDName[lit] = true
					}
					return true
				})
			}
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING || !strings.Contains(lit.Value, "owner_confirmed_at") {
					return true
				}
				if !inIDName[lit] || writeSQL.MatchString(lit.Value) || !strings.Contains(strings.ToUpper(lit.Value), "SELECT") {
					t.Errorf("%s touches owner_confirmed_at outside read-only IdentityDisplayName SELECT", rel)
				}
				return true
			})
			continue
		}
		if strings.Contains(read(t, rel), "owner_confirmed_at") {
			t.Errorf("%s touches owner_confirmed_at: only ConfirmIdentity (owner CLI) may set it", rel)
		}
	}
	m := read(t, "migrations/021_identities_processor_columns.sql")
	if strings.Contains(m, "owner_confirmed_at") && !strings.Contains(m, "REVOKE INSERT, UPDATE ON identities FROM context_processor") {
		t.Error("021 must revoke the processor's table-wide identities grants")
	}
	for _, line := range strings.Split(m, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "GRANT") && strings.Contains(line, "owner_confirmed_at") {
			t.Errorf("processor grant includes owner_confirmed_at: %s", line)
		}
	}
}

// globGo lists the non-test .go files directly in each directory, repo
// relative. It fails if a directory has none, so a rename cannot empty a scan.
func globGo(t *testing.T, dirs ...string) []string {
	t.Helper()
	var out []string
	for _, d := range dirs {
		m, err := filepath.Glob(filepath.Join(root(t), d, "*.go"))
		if err != nil || len(m) == 0 {
			t.Fatalf("glob %s: %v (%d files)", d, err, len(m))
		}
		for _, f := range m {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			rel, _ := filepath.Rel(root(t), f)
			out = append(out, rel)
		}
	}
	return out
}

// SA-RPT-26 C5: the owner credential is out of every service account's reach.
// database-url-owner has a secret and no version, and nothing grants a service
// account access to it: no per-secret binding, and no project-level
// secretAccessor / secretmanager.admin / secretmanager.viewer role that would
// cover it. context_housekeeping, context-bridge, context-mcp and the migrator
// are named, but the check is over every binding, so a new account cannot slip in.
// "No runtime service account" is the claim: infra/bootstrap gives the deployer
// account project-wide cloudsql.admin and secretmanager.admin, a pre-existing
// root of trust reachable only through the dispatch-only Deploy workflow; a read
// by it trips the secret_access_unexpected_principal alert (R2-F3).
func TestC5OwnerSecretHasNoAccessorAndNoVersion(t *testing.T) {
	tfs, err := filepath.Glob(filepath.Join(root(t), "infra/terraform/*.tf"))
	if err != nil || len(tfs) == 0 {
		t.Fatal("no terraform files")
	}
	hasSecret := false
	for _, f := range tfs {
		rel, _ := filepath.Rel(root(t), f)
		src := read(t, rel)
		for _, ref := range []string{"database_url_owner", "database-url-owner"} {
			if !strings.Contains(src, ref) {
				continue
			}
			if rel != "infra/terraform/owner.tf" {
				t.Errorf("%s mentions %s: only owner.tf may define or reference the owner secret", rel, ref)
			}
		}
		// Project-level secret roles cover every secret, the owner's included.
		for _, role := range []string{"roles/secretmanager.secretAccessor", "roles/secretmanager.admin", "roles/secretmanager.viewer"} {
			for _, blk := range regexp.MustCompile(`(?s)resource "google_project_iam_(?:member|binding|policy)"[^\n]*\{.*?\n\}`).FindAllString(src, -1) {
				if strings.Contains(blk, role) {
					t.Errorf("%s: a project-level %s binding would reach database-url-owner", rel, role)
				}
			}
		}
		if rel == "infra/terraform/owner.tf" {
			hasSecret = strings.Contains(src, `resource "google_secret_manager_secret" "database_url_owner"`)
			for _, bad := range []string{"google_sql_user", "google_secret_manager_secret_version", "google_secret_manager_secret_iam", "secretAccessor", "random_password", "secret_data", "serviceAccount:"} {
				if strings.Contains(src, bad) {
					t.Errorf("owner.tf contains %q: the owner secret has no version, no accessor and no generated password", bad)
				}
			}
		}
	}
	if !hasSecret {
		t.Error("owner.tf must define google_secret_manager_secret.database_url_owner")
	}
	// R2-F1: no Terraform file declares a Cloud SQL user or a password for the
	// owner (state would hold it, and the deployer can read state).
	for _, f := range tfs {
		rel, _ := filepath.Rel(root(t), f)
		src := read(t, rel)
		if regexp.MustCompile(`(?s)resource\s+"google_sql_user"\s+"[^"]*"\s*\{[^}]*context_owner`).MatchString(src) ||
			regexp.MustCompile(`resource\s+"random_password"\s+"[^"]*owner`).MatchString(src) {
			t.Errorf("%s declares a Cloud SQL user or random_password for context_owner", rel)
		}
	}
	// No accessor map entry (secrets.tf iterates a map of secret -> member).
	sec := read(t, "infra/terraform/secrets.tf")
	if strings.Contains(sec, "database_url_owner") {
		t.Error("secrets.tf binds the owner secret")
	}
}
