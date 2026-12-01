package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// templateSuffix marks a config file of a Git stack that needs the stack's
// secrets filled in: `config/app.json.wharf.tmpl` is rendered at deploy time
// into `config/app.json`, next to it, which the compose file then uses like
// any other file (`configs: x: file: config/app.json`). The suffix is
// deliberately specific: a plain `.tmpl` is what Go's own templates use, and a
// stack repository that also holds an application's source must never have
// files rendered, or a deploy refused, that did not ask for it. A repository
// with no such file behaves exactly as before.
const templateSuffix = ".wharf.tmpl"

// placeholderExpr is what may sit between `${` and `}`: a variable name, and
// optionally a filter after a pipe. Anything else is refused rather than
// copied through, so a typo can never reach a container as literal text.
var placeholderExpr = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)(?:\|([A-Za-z0-9_]+))?$`)

type templateProblem struct {
	line int
	msg  string
}

// renderTemplate replaces every `${NAME}` of src with the stack's variable of
// that name, and `${NAME|json}` with the same value escaped to sit inside a
// JSON string (the quotes are the template's own). `$${` is a literal `${`.
//
// Strict on purpose, like secrets.refs.yaml: an unset variable, a malformed
// placeholder or an unknown filter is a problem, never an empty string or a
// pass-through, and every problem of the file is returned, not just the first.
// A problem names the variable and the line, never a value.
func renderTemplate(src []byte, env map[string]string) ([]byte, []templateProblem) {
	var (
		out      bytes.Buffer
		problems []templateProblem
		line     = 1
	)
	problem := func(format string, args ...any) {
		problems = append(problems, templateProblem{line: line, msg: fmt.Sprintf(format, args...)})
	}

	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == '\n':
			line++
			out.WriteByte(c)
			i++
		case c != '$':
			out.WriteByte(c)
			i++
		case bytes.HasPrefix(src[i:], []byte("$${")):
			out.WriteString("${")
			i += 3
		case bytes.HasPrefix(src[i:], []byte("${")):
			end := bytes.IndexByte(src[i+2:], '}')
			if end < 0 || bytes.IndexByte(src[i+2:i+2+end], '\n') >= 0 {
				problem("unterminated ${ (write $${ for a literal ${)")
				i += 2
				continue
			}
			expr := string(src[i+2 : i+2+end])
			i += 2 + end + 1

			m := placeholderExpr.FindStringSubmatch(expr)
			if m == nil {
				problem("malformed placeholder ${%s}: expected ${NAME} or ${NAME|json} (write $${ for a literal ${)", shorten(expr, 40))
				continue
			}
			value, ok := env[m[1]]
			if !ok {
				problem("${%s} is not set: this stack has no secret with that name", m[1])
				continue
			}
			switch m[2] {
			case "":
				out.WriteString(value)
			case "json":
				out.WriteString(jsonEscape(value))
			default:
				problem("unknown filter %q in ${%s}: only json exists", m[2], expr)
			}
		default:
			// A lone "$" that opens no placeholder.
			out.WriteByte(c)
			i++
		}
	}
	return out.Bytes(), problems
}

// jsonEscape returns s as it must be written between the quotes of a JSON
// string: `"` and `\` escaped, control characters as \uXXXX, newlines as \n.
// HTML escaping is off: `<`, `>` and `&` are valid in JSON as they are, and a
// password containing one should reach the application unchanged.
func jsonEscape(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		// Encoding a string cannot fail; keep the compiler and a future
		// reader honest rather than swallow it silently.
		panic("encode string: " + err.Error())
	}
	quoted := strings.TrimSuffix(buf.String(), "\n")
	return quoted[1 : len(quoted)-1]
}

func shorten(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

// findTemplates lists, in a stable order, every `*.wharf.tmpl` under root
// (the compose file's directory). WalkDir does not follow symlinked
// directories; a symlinked template is listed so that readRepoFile refuses it
// by name, rather than being skipped without a word.
func findTemplates(root string) ([]string, error) {
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), templateSuffix) && d.Name() != templateSuffix {
			found = append(found, path)
		}
		return nil
	})
	return found, err
}

// renderTemplates renders every `*.wharf.tmpl` under root with env (the
// stack's variables, the same ones `${KEY}` reads in the compose file) into
// the file next to it without the suffix, and returns the rendered files' paths
// relative to root.
//
// All or nothing: every template is rendered in memory first, and nothing is
// written unless all of them are clean, so a deploy that fails here leaves
// no half-filled file, and no secret, on the disk. It runs before the .env and
// secrets/ files are written for the same reason.
//
// A rendered file holds secrets in plain text and must outlive this call (a
// container that restarts needs its bind-mounted source), like secrets/<KEY>,
// so it lives in the stack's directory, which the next deploy wipes with its
// re-clone. It keeps the permissions of its template: a plain checkout gives
// 0644, which is what the same file had before it held a secret.
func renderTemplates(root string, env map[string]string) (rendered []string, err error) {
	paths, err := findTemplates(root)
	if err != nil {
		return nil, fmt.Errorf("look for %s files: %w", templateSuffix, err)
	}
	if len(paths) == 0 {
		return nil, nil
	}

	type job struct {
		rel     string
		outPath string
		out     []byte
		perm    os.FileMode
	}
	var (
		jobs     []job
		problems []string
	)
	for _, path := range paths {
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			rel = path
		}
		rel = filepath.ToSlash(rel)

		src, _, readErr := readRepoFile(path)
		if readErr != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", rel, readErr))
			continue
		}
		outPath := strings.TrimSuffix(path, templateSuffix)
		if _, statErr := os.Lstat(outPath); statErr == nil {
			problems = append(problems, fmt.Sprintf("%s: %s already exists next to it; keep only one of the two", rel, filepath.Base(outPath)))
			continue
		}
		info, statErr := os.Lstat(path)
		if statErr != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", rel, statErr))
			continue
		}

		out, fileProblems := renderTemplate(src, env)
		for _, p := range fileProblems {
			problems = append(problems, fmt.Sprintf("%s:%d: %s", rel, p.line, p.msg))
		}
		if len(fileProblems) > 0 {
			continue
		}
		jobs = append(jobs, job{
			rel:     strings.TrimSuffix(rel, templateSuffix),
			outPath: outPath,
			out:     out,
			perm:    info.Mode().Perm() &^ 0o022,
		})
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("render %s files: %d problem(s), nothing was deployed:\n  %s",
			templateSuffix, len(problems), strings.Join(problems, "\n  "))
	}

	var written []string
	for _, j := range jobs {
		if err := os.WriteFile(j.outPath, j.out, j.perm); err != nil {
			for _, w := range written {
				os.Remove(w)
			}
			return nil, fmt.Errorf("write %s: %w", j.rel, err)
		}
		written = append(written, j.outPath)
		rendered = append(rendered, j.rel)
	}
	return rendered, nil
}
