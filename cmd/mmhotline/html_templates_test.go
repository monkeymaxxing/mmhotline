package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// HTML pages and HTML emails are written in templ templates so broken markup
// or field names fail at build time rather than at request time. A tiny
// exception must explain why in a comment starting with "// html/template allowed:".
func TestGoCodeUsesTemplInsteadOfHTMLTemplate(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()

	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly|parser.ParseComments)
			if err != nil {
				return err
			}
			for _, imp := range file.Imports {
				unquoted, err := strconv.Unquote(imp.Path.Value)
				if err != nil || unquoted != "html/template" {
					continue
				}
				if hasHTMLTemplateAllowance(file.Comments) {
					continue
				}
				rel, _ := filepath.Rel(root, path)
				t.Errorf("%s imports html/template; write HTML in a .templ file (or document a tiny exception with a // html/template allowed: comment)", rel)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func hasHTMLTemplateAllowance(groups []*ast.CommentGroup) bool {
	for _, group := range groups {
		for _, comment := range group.List {
			if strings.HasPrefix(strings.TrimSpace(comment.Text), "// html/template allowed:") {
				return true
			}
		}
	}
	return false
}
