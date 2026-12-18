package fit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// BUI-25 (Security Reviewer SA-RPT-114): static half of the acceptance criteria.
// Test names map to the AC ids (TestBUI25AC<id>...).

// bui25File parses one repo Go file.
func bui25File(t *testing.T, rel string) (*token.FileSet, *ast.File) {
	t.Helper()
	fs := token.NewFileSet()
	f, err := parser.ParseFile(fs, filepath.Join(root(t), rel), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	return fs, f
}

// bui25Consts returns the file's top-level string constants.
func bui25Consts(f *ast.File) map[string]string {
	out := map[string]string{}
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, s := range g.Specs {
			v := s.(*ast.ValueSpec)
			for i, n := range v.Names {
				if i < len(v.Values) {
					if b, ok := v.Values[i].(*ast.BasicLit); ok && b.Kind == token.STRING {
						out[n.Name], _ = strconv.Unquote(b.Value)
					}
				}
			}
		}
	}
	return out
}

// bui25Const folds e to a constant string: literals, same-file string
// constants and + of those. ok is false for anything else.
func bui25Const(e ast.Expr, consts map[string]string) (string, bool) {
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
	case *ast.ParenExpr:
		return bui25Const(x.X, consts)
	case *ast.BinaryExpr:
		if x.Op != token.ADD {
			return "", false
		}
		l, ok1 := bui25Const(x.X, consts)
		r, ok2 := bui25Const(x.Y, consts)
		return l + r, ok1 && ok2
	}
	return "", false
}

func TestBUI25ACB1MCPBudgetConstants(t *testing.T) {
	st := read(t, "internal/store/store.go")
	for name, want := range map[string]string{"MCPQueryMaxConns": "2", "MCPProbeConns": "1", "DefaultMaxConns": "3"} {
		m := regexp.MustCompile(`\b` + name + `\s*=\s*(\d+)`).FindStringSubmatch(st)
		if m == nil || m[1] != want {
			t.Errorf("store.%s = %v, want %s", name, m, want)
		}
	}
	// The MCP pool is sized by MCPQueryMaxConns in OpenMCP, not DefaultMaxConns.
	open := read(t, "internal/store/mcpopen.go")
	if !strings.Contains(open, "cfg.MaxConns = MCPQueryMaxConns") || strings.Contains(open, "DefaultMaxConns") {
		t.Error("mcpopen.go must cap the MCP pool at MCPQueryMaxConns")
	}
	cmds := read(t, "cmd/context/commands.go")
	fn := cmds[strings.Index(cmds, "func cmdMCP("):]
	fn = fn[:strings.Index(fn, "\n}\n")]
	if strings.Contains(fn, "DefaultMaxConns") || !strings.Contains(fn, "openMCPStoreAt(") {
		t.Error("cmdMCP must open through openMCPStoreAt (store.OpenMCP), not DefaultMaxConns")
	}
	// The fit budget reads the new constants (TestConnectionBudgetFitsDBF1Micro).
	sent := read(t, "internal/fit/sentinel_test.go")
	if !strings.Contains(sent, `konst("MCPQueryMaxConns"), konst("MCPProbeConns")`) || strings.Contains(sent, `konst("DefaultMaxConns")`) {
		t.Error("the connection budget must sum instances x (MCPQueryMaxConns + MCPProbeConns)")
	}
}

func TestBUI25ACQ1UnfilteredSQLHasNoPersonBranch(t *testing.T) {
	_, f := bui25File(t, "internal/store/search.go")
	consts := bui25Consts(f)
	plain, person := consts["searchSQL"], consts["searchByPersonSQL"]
	if plain == "" || person == "" {
		t.Fatal("searchSQL / searchByPersonSQL constants not found")
	}
	for _, bad := range []string{"person_merge_aliases", "$9", "al AS", "d.person_id IN", "d.person_id ="} {
		if strings.Contains(plain, bad) {
			t.Errorf("searchSQL (no person filter) contains %q", bad)
		}
	}
	if !strings.Contains(plain, "ORDER BY d.embedding <=> $5::vector\n") {
		t.Error("searchSQL lost the HNSW-ordered semantic branch")
	}
	for _, want := range []string{
		"al AS MATERIALIZED (",
		"SELECT unnest(person_merge_aliases($3::uuid)) AS pid",
		"FROM al\n\t\t\t\tCROSS JOIN LATERAL (",
		"AND d.person_id = al.pid",
		"OFFSET 0",
		"ORDER BY e.dist, e.id",
		"ORDER BY b.dist, b.id",
		"AND d.embedding IS NOT NULL",
		"AND ($9 OR d.deleted_at IS NULL)",
	} {
		if !strings.Contains(person, want) {
			t.Errorf("searchByPersonSQL lost %q", want)
		}
	}
	if strings.Count(person, "person_merge_aliases(") != 1 {
		t.Error("searchByPersonSQL must compute the alias set exactly once")
	}
	src := read(t, "internal/store/search.go")
	if !regexp.MustCompile(`if q\.PersonID != nil \{\s*b\.Queue\(searchByPersonSQL,`).MatchString(src) ||
		!regexp.MustCompile(`\} else \{\s*b\.Queue\(searchSQL,`).MatchString(src) {
		t.Error("searchByPersonSQL must be used only when PersonID != nil, searchSQL otherwise")
	}
}

func TestBUI25ACQ5SearchSQLIsConstantWithBoundParameters(t *testing.T) {
	_, f := bui25File(t, "internal/store/search.go")
	consts := bui25Consts(f)
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == "fmt" && sel.Sel.Name == "Sprintf" {
			t.Errorf("search.go calls fmt.Sprintf")
		}
		idx := -1
		switch sel.Sel.Name {
		case "Query", "QueryRow", "Exec":
			idx = 1
		case "Queue":
			idx = 0
		}
		if idx >= 0 && len(call.Args) > idx {
			if _, ok := bui25Const(call.Args[idx], consts); !ok {
				t.Errorf("search.go %s: SQL is not a constant expression", sel.Sel.Name)
			}
		}
		return true
	})
}

// bui25ProdGo lists production Go files under internal/ and cmd/.
func bui25ProdGo(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.Walk(filepath.Join(root(t), dir), func(p string, fi os.FileInfo, err error) error {
			if err != nil || fi.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			rel, _ := filepath.Rel(root(t), p)
			out = append(out, rel)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestBUI25ACD4StatementTimeoutOnlyInOpenMCP(t *testing.T) {
	allowed := map[string]bool{
		"internal/store/mcpopen.go:OpenMCP":            true, // RuntimeParams, every MCP connection
		"internal/store/search.go:searchTxSettingsSQL": true, // set_config(..., true): transaction-local
		// BUI-28 r15: SET LOCAL in the corpus scan's own read-only transaction
		// (fixed integer from corpusScanBudget; transaction-local).
		"internal/store/owner_people.go:corpusSentToBudgeted": true,
		// BUI-31: SET LOCAL in sent_check's bounded 5 s read-only transaction
		// (fixed integer constant; transaction-local).
		"internal/store/sent_check.go:SentCheck": true,
	}
	found := map[string]bool{}
	for _, rel := range bui25ProdGo(t) {
		_, f := bui25File(t, rel)
		for _, d := range f.Decls {
			name := ""
			switch x := d.(type) {
			case *ast.FuncDecl:
				name = x.Name.Name
			case *ast.GenDecl:
				if len(x.Specs) > 0 {
					if v, ok := x.Specs[0].(*ast.ValueSpec); ok {
						name = v.Names[0].Name
					}
				}
			}
			ast.Inspect(d, func(n ast.Node) bool {
				b, ok := n.(*ast.BasicLit)
				if !ok || b.Kind != token.STRING {
					return true
				}
				s, _ := strconv.Unquote(b.Value)
				low := strings.ToLower(s)
				if strings.Contains(low, "alter role") {
					t.Errorf("%s:%s: ALTER ROLE in production Go", rel, name)
				}
				if strings.Contains(low, "statement_timeout") {
					key := rel + ":" + name
					found[key] = true
					if !allowed[key] {
						t.Errorf("%s: statement_timeout outside OpenMCP and the search transaction", key)
					}
				}
				return true
			})
		}
	}
	for k := range allowed {
		if !found[k] {
			t.Errorf("%s: expected statement_timeout not found", k)
		}
	}
	// OpenMCP sets it after the URL is parsed (mcpPoolConfig), so a URL
	// value cannot win.
	open := read(t, "internal/store/mcpopen.go")
	fn := open[strings.Index(open, "func OpenMCP("):]
	fn = fn[:strings.Index(fn, "\n}\n")]
	if strings.Index(fn, "mcpPoolConfig(") > strings.Index(fn, `RuntimeParams["statement_timeout"]`) {
		t.Error("OpenMCP must set statement_timeout after parsing the URL")
	}
	if !strings.Contains(open, "BuildContextWatcherHandler = mcpContextWatcher") ||
		!strings.Contains(open, "pgconn.CancelRequestContextWatcherHandler{Conn: c, CancelRequestDelay: 0, DeadlineDelay: mcpCancelDeadlineDelay}") ||
		!strings.Contains(open, "mcpCancelDeadlineDelay = 2 * time.Second") {
		t.Error("BUI25-M1: the MCP pool must use the cancel-request context handler")
	}
	// Only the MCP command opens through OpenMCP.
	for _, rel := range bui25ProdGo(t) {
		src := read(t, rel)
		if strings.Contains(src, "store.OpenMCP(") && rel != "cmd/context/main.go" {
			t.Errorf("%s calls store.OpenMCP; only openMCPStoreAt may", rel)
		}
		if strings.Contains(src, "openMCPStoreAt(ctx") && rel != "cmd/context/commands.go" && rel != "cmd/context/main.go" {
			t.Errorf("%s calls openMCPStoreAt; only cmdMCP may", rel)
		}
	}
	if !strings.Contains(read(t, "cmd/context/main.go"), "migrations.Ensure(ctx, st.Pool)") {
		t.Error("the MCP open path must keep migrations.Ensure")
	}
	// No migration sets a timeout or plan mode (no role default change).
	ents, err := os.ReadDir(filepath.Join(root(t), "migrations"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(root(t), "migrations", e.Name()))
		low := strings.ToLower(string(b))
		if strings.Contains(low, "statement_timeout") || strings.Contains(low, "plan_cache_mode") {
			t.Errorf("migrations/%s sets statement_timeout or plan_cache_mode", e.Name())
		}
	}
}

// TestBUI25ACS1DiffTouchesNoInfraAndAddsNoEnv checks the working tree
// against its merge base with main: no infra/, .github/, migrations/ or
// scripts/ path, and no new environment read in Go. It skips where git or a
// main ref is unavailable (for example a source tarball).
func TestBUI25ACS1DiffTouchesNoInfraAndAddsNoEnv(t *testing.T) {
	dir := root(t)
	git := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.Output()
		return string(out), err
	}
	base := ""
	for _, ref := range []string{"main", "origin/main"} {
		if out, err := git("merge-base", ref, "HEAD"); err == nil {
			base = strings.TrimSpace(out)
			break
		}
	}
	if base == "" {
		t.Skip("no git or no main ref")
	}
	// BUI-25 merged as 22f9410; once that commit is in the base, this guard
	// no longer describes the branch under test (later changes may touch
	// migrations/ or scripts/ under their own review).
	if _, err := git("merge-base", "--is-ancestor", "22f9410dc2fdffc36866ed3a73b4e131ae05a1a0", base); err == nil {
		t.Skip("BUI-25 already merged into the base")
	}
	names, err := git("diff", "--name-only", base)
	if err != nil {
		t.Skip("git diff unavailable")
	}
	untracked, _ := git("ls-files", "--others", "--exclude-standard")
	paths := strings.Fields(names + "\n" + untracked)
	for _, p := range paths {
		for _, bad := range []string{"infra/", ".github/", "migrations/", "scripts/"} {
			if strings.HasPrefix(p, bad) {
				t.Errorf("BUI-25 diff touches %s", p)
			}
		}
	}
	patch, err := git("diff", "-U0", base, "--", "*.go")
	if err != nil {
		t.Skip("git diff unavailable")
	}
	added := []string{}
	for _, l := range strings.Split(patch, "\n") {
		if strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++") {
			added = append(added, l)
		}
	}
	for _, p := range strings.Fields(untracked) {
		if strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
			b, _ := os.ReadFile(filepath.Join(dir, p))
			added = append(added, strings.Split(string(b), "\n")...)
		}
	}
	env := regexp.MustCompile(`os\.(Getenv|LookupEnv)\(`)
	for _, l := range added {
		if env.MatchString(l) {
			t.Errorf("BUI-25 adds an environment read: %q", strings.TrimSpace(l))
		}
	}
}
