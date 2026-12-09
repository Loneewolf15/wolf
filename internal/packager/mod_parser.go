package packager

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"strings"
)

// ParseModFile parses a Go-style wolf.mod file into a Manifest.
func ParseModFile(path string) (*Manifest, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", path, err)
	}

	m := &Manifest{
		Dependencies: make(map[string]string),
	}

	scanner := bufio.NewScanner(bytes.NewReader(b))
	inRequireBlock := false

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}

		if inRequireBlock {
			if line == ")" {
				inRequireBlock = false
				continue
			}
			parts := strings.Fields(line)
			if len(parts) >= 2 {
				m.Dependencies[parts[0]] = parts[1]
			}
			continue
		}

		if strings.HasPrefix(line, "module ") {
			m.Name = strings.TrimSpace(strings.TrimPrefix(line, "module "))
		} else if strings.HasPrefix(line, "version ") {
			m.Version = strings.TrimSpace(strings.TrimPrefix(line, "version "))
		} else if strings.HasPrefix(line, "description ") {
			m.Description = strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "description ")), `"`)
		} else if line == "require (" {
			inRequireBlock = true
		} else if strings.HasPrefix(line, "require ") {
			// Single line require: require github.com/pkg v1.0.0
			parts := strings.Fields(line)
			if len(parts) >= 3 {
				m.Dependencies[parts[1]] = parts[2]
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	return m, nil
}

// WriteModFile writes a Manifest into a Go-style wolf.mod file.
func WriteModFile(path string, m *Manifest) error {
	var buf bytes.Buffer

	if m.Name != "" {
		buf.WriteString(fmt.Sprintf("module %s\n\n", m.Name))
	}
	if m.Version != "" {
		buf.WriteString(fmt.Sprintf("version %s\n\n", m.Version))
	}
	if m.Description != "" {
		buf.WriteString(fmt.Sprintf("description \"%s\"\n\n", m.Description))
	}

	if len(m.Dependencies) > 0 {
		buf.WriteString("require (\n")
		for pkg, ver := range m.Dependencies {
			buf.WriteString(fmt.Sprintf("\t%s %s\n", pkg, ver))
		}
		buf.WriteString(")\n")
	}

	return os.WriteFile(path, buf.Bytes(), 0644)
}
