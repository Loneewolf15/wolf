package formatter

import (
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"wolf/internal/lexer"
	"wolf/internal/parser"
)

func FormatFile(path string) error {
	content, err := ioutil.ReadFile(path)
	if err != nil {
		return err
	}

	l := lexer.New(string(content), path)
	tokens, _ := l.Tokenize()
	p := parser.New(tokens, path)
	prog, parseErrs := p.Parse()

	if len(parseErrs) > 0 {
		return fmt.Errorf("parse errors: %v", parseErrs)
	}

	f := New()
	formatted := f.Format(prog)

	return ioutil.WriteFile(path, []byte(formatted), 0644)
}

func FormatDir(dir string) error {
	return filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && filepath.Ext(path) == ".wolf" {
			err := FormatFile(path)
			if err != nil {
				fmt.Printf("Error formatting %s: %v\n", path, err)
			} else {
				fmt.Printf("Formatted %s\n", path)
			}
		}
		return nil
	})
}
