// releaseversion 只解析标准输入的 Go 源码，从包级常量声明中读取版本字面量。
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"strconv"
)

func readNumber(source io.Reader) (string, error) {
	file, err := parser.ParseFile(token.NewFileSet(), "version.go", source, parser.SkipObjectResolution)
	if err != nil {
		return "", err
	}
	var value string
	var count int
	var literal bool
	for _, declaration := range file.Decls {
		group, ok := declaration.(*ast.GenDecl)
		if !ok || group.Tok != token.CONST {
			continue
		}
		for _, spec := range group.Specs {
			values := spec.(*ast.ValueSpec)
			for index, name := range values.Names {
				if name.Name != "Number" {
					continue
				}
				count++
				if index < len(values.Values) {
					if expr, ok := values.Values[index].(*ast.BasicLit); ok && expr.Kind == token.STRING {
						value, err = strconv.Unquote(expr.Value)
						literal = err == nil
					}
				}
			}
		}
	}
	if count != 1 {
		return "", fmt.Errorf("expected exactly one Number constant, found %d", count)
	}
	if !literal {
		return "", fmt.Errorf("Number constant must have an explicit string literal")
	}
	return value, nil
}

func run(source io.Reader, stdout, stderr io.Writer) int {
	number, err := readNumber(source)
	if err == nil {
		_, err = fmt.Fprint(stdout, number)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func main() { os.Exit(run(os.Stdin, os.Stdout, os.Stderr)) }
