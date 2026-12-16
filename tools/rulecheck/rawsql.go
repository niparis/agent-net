package main

import (
	"go/ast"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// RawSQLAnalyzer reports raw SQL outside the packages that own it (B13). The
// gateway side reaches the database only through sqlc queries in internal/db,
// so a statement cannot come back in beside them. The check has no allowlist:
// a call either belongs to an owner package or it is reported.
var RawSQLAnalyzer = &analysis.Analyzer{
	Name: "rawsql",
	Doc:  "reports raw SQL outside internal/db, internal/daemon and internal/sqlitecache (B13)",
	Run:  runRawSQL,
}

// rawSQLOwners are the internal packages that may run raw SQL: the database
// package and every package under it, the daemon and every package under it,
// and the SQLite cache.
var rawSQLOwners = []string{"db", "daemon", "sqlitecache"}

// sqlStatementMethods are the names of the calls that run a statement. A call
// is reported only when its result is a database/sql type, so a method with
// the same name in another package, such as url.URL.Query, is not.
var sqlStatementMethods = map[string]bool{
	"Query":           true,
	"QueryContext":    true,
	"QueryRow":        true,
	"QueryRowContext": true,
	"Exec":            true,
	"ExecContext":     true,
	"Prepare":         true,
	"PrepareContext":  true,
}

func runRawSQL(pass *analysis.Pass) (any, error) {
	if rawSQLOwned(pass.Pkg.Path()) {
		return nil, nil
	}
	for _, file := range pass.Files {
		// A test may run SQL to set up its fixtures.
		if strings.HasSuffix(pass.Fset.Position(file.Pos()).Filename, "_test.go") {
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fn := calledFunc(pass.TypesInfo, call)
			switch {
			case fn == nil:
			case isSQLOpen(fn):
				pass.Reportf(call.Pos(), "sql.%s opens a database outside internal/db (B13): open it in internal/db", fn.Name())
			case sqlStatementMethods[fn.Name()] && returnsSQLType(fn):
				pass.Reportf(call.Pos(), "%s runs raw SQL outside internal/db (B13): write the statement as a sqlc query in its internal/db/<domain> package", fn.Name())
			}
			return true
		})
	}
	return nil, nil
}

// rawSQLOwned reports whether path is one of the owner packages or sits under
// one. It matches the path after the module's internal/ folder, so the same
// rule holds for the real import path and for a fixture's short path.
func rawSQLOwned(path string) bool {
	rest, ok := strings.CutPrefix(path, "internal/")
	if !ok {
		_, rest, ok = strings.Cut(path, "/internal/")
		if !ok {
			return false
		}
	}
	first, _, _ := strings.Cut(rest, "/")
	return slices.Contains(rawSQLOwners, first)
}

// isSQLOpen reports database/sql.Open and database/sql.OpenDB.
func isSQLOpen(fn *types.Func) bool {
	if fn.Pkg() == nil || fn.Pkg().Path() != "database/sql" {
		return false
	}
	if fn.Type().(*types.Signature).Recv() != nil {
		return false
	}
	return fn.Name() == "Open" || fn.Name() == "OpenDB"
}

// returnsSQLType reports whether one result of fn is a type of database/sql,
// such as *sql.Rows, *sql.Row, sql.Result or *sql.Stmt.
func returnsSQLType(fn *types.Func) bool {
	results := fn.Type().(*types.Signature).Results()
	for i := range results.Len() {
		t := results.At(i).Type()
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
		}
		named, ok := t.(*types.Named)
		if ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "database/sql" {
			return true
		}
	}
	return false
}
