package guidance

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The chief of staff is gone (decision 0222) and "chief" reaches no session, so
// no text agent-net ships may send an agent there: guidance, tool descriptions,
// briefs, place lines, notices or plugin messages. Much of that text is built
// at run time, so the source is what gets read: Go string literals, and every
// other file whole.
func TestNoShippedTextNamesTheChief(t *testing.T) {
	chief := regexp.MustCompile(`(?i)chief`)
	root := filepath.Join("..", "..")
	for _, dir := range []string{"cmd", "internal", "plugins"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				switch d.Name() {
				case "testdata", "test", "node_modules":
					return fs.SkipDir
				}
				return nil
			}
			name := filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))
			// The TUI still groups the chief messages already in history.
			if strings.HasSuffix(name, "_test.go") || name == "internal/tui/conversations.go" {
				return nil
			}
			if !strings.HasSuffix(name, ".go") {
				raw, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				for i, line := range strings.Split(string(raw), "\n") {
					if chief.MatchString(line) {
						t.Errorf("%s:%d names the chief: %.200s", name, i+1, line)
					}
				}
				return nil
			}
			files := token.NewFileSet()
			file, err := parser.ParseFile(files, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				text, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				// The migration that deletes the chief's rows has to name them.
				if chief.MatchString(text) && !strings.Contains(text, "'chief_session'") {
					t.Errorf("%s:%d names the chief: %.200s", name, files.Position(lit.Pos()).Line, text)
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
