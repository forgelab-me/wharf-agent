package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustRender(t *testing.T, src string, env map[string]string) string {
	t.Helper()
	out, problems := renderTemplate([]byte(src), env)
	if len(problems) > 0 {
		t.Fatalf("unexpected problems: %+v", problems)
	}
	return string(out)
}

func writeTemplateFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRenderTemplateSubstitutes(t *testing.T) {
	env := map[string]string{"DB_PASSWORD": "s3cret", "HOST": "database"}
	got := mustRender(t, "Server=${HOST};Password=${DB_PASSWORD};", env)
	if want := "Server=database;Password=s3cret;"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRenderTemplateEmptyValueIsFine(t *testing.T) {
	// Set but empty is a value; only *absent* is a problem.
	got := mustRender(t, "[${EMPTY}]", map[string]string{"EMPTY": ""})
	if got != "[]" {
		t.Fatalf("got %q", got)
	}
}

func TestRenderTemplateDoesNotExpandInsideValues(t *testing.T) {
	// A secret that itself looks like a placeholder is data, not syntax.
	env := map[string]string{"A": "${B}", "B": "nope"}
	got := mustRender(t, "${A}", env)
	if got != "${B}" {
		t.Fatalf("value was expanded again: %q", got)
	}
}

func TestRenderTemplateLiteralDollars(t *testing.T) {
	env := map[string]string{"X": "1"}
	cases := map[string]string{
		"$${X}":       "${X}",     // escaped: literal, not substituted
		"cost: $5":    "cost: $5", // a lone $ is just a $
		"$$":          "$$",
		"end$":        "end$",
		"$ {X}":       "$ {X}", // a space: not a placeholder
		"a$${X}b${X}": "a${X}b1",
	}
	for in, want := range cases {
		if got := mustRender(t, in, env); got != want {
			t.Errorf("render(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRenderTemplateJSONFilterRoundTrips(t *testing.T) {
	// The whole point of |json: whatever the secret holds, the file stays valid
	// JSON and the application reads back exactly the stored value.
	passwords := []string{
		`plain`,
		`mJ41C-36gQ[P`,
		`with "quotes" inside`,
		`back\slash and \" mix`,
		"two\nlines\tand tab",
		`<tag> & ampersand`,
		`unicode é 日本`,
		`dollar $HOME ${NOT_A_VAR} $$`,
	}
	for _, pw := range passwords {
		src := `{"Password": "${PW|json}", "Other": 1}`
		out := mustRender(t, src, map[string]string{"PW": pw})

		var parsed struct {
			Password string
			Other    int
		}
		if err := json.Unmarshal([]byte(out), &parsed); err != nil {
			t.Errorf("password %q: rendered file is not valid JSON: %v\n%s", pw, err, out)
			continue
		}
		if parsed.Password != pw {
			t.Errorf("password %q came back as %q", pw, parsed.Password)
		}
	}
}

func TestRenderTemplateJSONFilterLeavesHTMLCharsAlone(t *testing.T) {
	got := mustRender(t, `"${V|json}"`, map[string]string{"V": "<a&b>"})
	if got != `"<a&b>"` {
		t.Fatalf("got %q, want the characters unescaped", got)
	}
}

func TestRenderTemplateWithoutFilterIsRaw(t *testing.T) {
	// Without |json the value goes in as is: it is the template author's call
	// that this is not inside a JSON string.
	got := mustRender(t, `${V}`, map[string]string{"V": `a"b`})
	if got != `a"b` {
		t.Fatalf("got %q", got)
	}
}

func TestRenderTemplateProblemsAreStrictAndLocated(t *testing.T) {
	env := map[string]string{"OK": "v"}
	src := strings.Join([]string{
		`line one ${OK}`,         // 1: fine
		`two ${MISSING}`,         // 2: unset
		`three ${bad name}`,      // 3: malformed
		`four ${OK|upper}`,       // 4: unknown filter
		`five ${OK`,              // 5: unterminated
		`six ${ OK }`,            // 6: spaces are malformed
		`seven ${MISSING2|json}`, // 7: unset, with a filter
	}, "\n")

	_, problems := renderTemplate([]byte(src), env)

	wantLines := []int{2, 3, 4, 5, 6, 7}
	if len(problems) != len(wantLines) {
		t.Fatalf("got %d problems, want %d: %+v", len(problems), len(wantLines), problems)
	}
	for i, p := range problems {
		if p.line != wantLines[i] {
			t.Errorf("problem %d is on line %d, want %d (%s)", i, p.line, wantLines[i], p.msg)
		}
	}
	if !strings.Contains(problems[0].msg, "MISSING") {
		t.Errorf("an unset variable's problem should name it: %q", problems[0].msg)
	}
}

func TestRenderTemplateProblemsNeverLeakValues(t *testing.T) {
	env := map[string]string{"SECRET": "hunter2-do-not-print"}
	_, problems := renderTemplate([]byte("${SECRET|nope} ${MISSING}"), env)
	if len(problems) == 0 {
		t.Fatal("expected problems")
	}
	for _, p := range problems {
		if strings.Contains(p.msg, "hunter2") {
			t.Fatalf("a problem message contains a secret value: %q", p.msg)
		}
	}
}

func TestRenderTemplateNilEnv(t *testing.T) {
	// A stack with no secrets at all still renders a template that has no
	// placeholder, and refuses one that has.
	if got := mustRender(t, "static", nil); got != "static" {
		t.Fatalf("got %q", got)
	}
	if _, problems := renderTemplate([]byte("${X}"), nil); len(problems) != 1 {
		t.Fatalf("got %+v", problems)
	}
}

func TestRenderTemplatesWritesNextToTheTemplate(t *testing.T) {
	root := t.TempDir()
	writeTemplateFile(t, root, "config/repository.json.wharf.tmpl", `{"Password": "${PW|json}"}`)
	writeTemplateFile(t, root, "agent.json.wharf.tmpl", `{"Host": "${HOST}"}`)

	rendered, err := renderTemplates(root, map[string]string{"PW": `p"w`, "HOST": "database"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if len(rendered) != 2 {
		t.Fatalf("rendered %v", rendered)
	}

	got, err := os.ReadFile(filepath.Join(root, "config", "repository.json"))
	if err != nil {
		t.Fatalf("output not written: %v", err)
	}
	if want := `{"Password": "p\"w"}`; string(got) != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	if _, err := os.Stat(filepath.Join(root, "agent.json")); err != nil {
		t.Fatalf("second output not written: %v", err)
	}
	// The template stays: it holds no secret, and it is what is in Git.
	if _, err := os.Stat(filepath.Join(root, "config", "repository.json.wharf.tmpl")); err != nil {
		t.Fatalf("template was removed: %v", err)
	}
}

func TestRenderTemplatesReportsRelativeSlashPaths(t *testing.T) {
	root := t.TempDir()
	writeTemplateFile(t, root, "config/a.json.wharf.tmpl", "{}")
	rendered, err := renderTemplates(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rendered) != 1 || rendered[0] != "config/a.json" {
		t.Fatalf("got %v", rendered)
	}
}

func TestRenderTemplatesKeepsTheTemplatesPermissions(t *testing.T) {
	root := t.TempDir()
	path := writeTemplateFile(t, root, "a.conf.wharf.tmpl", "x")
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := renderTemplates(root, nil); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(root, "a.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("mode %o, want 640", info.Mode().Perm())
	}
}

func TestRenderTemplatesAllOrNothing(t *testing.T) {
	// One bad template must leave the good one unwritten too: no half-filled
	// stack, and no secret on the disk of a deploy that is going to fail.
	root := t.TempDir()
	writeTemplateFile(t, root, "good.json.wharf.tmpl", `{"a": "${OK}"}`)
	writeTemplateFile(t, root, "bad.json.wharf.tmpl", `{"b": "${MISSING}"}`)

	_, err := renderTemplates(root, map[string]string{"OK": "v"})
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, name := range []string{"good.json", "bad.json"} {
		if _, statErr := os.Stat(filepath.Join(root, name)); !os.IsNotExist(statErr) {
			t.Errorf("%s was written although the deploy failed", name)
		}
	}
	if !strings.Contains(err.Error(), "bad.json.wharf.tmpl:1") || !strings.Contains(err.Error(), "MISSING") {
		t.Errorf("error should point at file, line and variable: %v", err)
	}
	if !strings.Contains(err.Error(), "nothing was deployed") {
		t.Errorf("error should say nothing was deployed: %v", err)
	}
}

func TestRenderTemplatesListsEveryProblemOfEveryFile(t *testing.T) {
	root := t.TempDir()
	writeTemplateFile(t, root, "one.wharf.tmpl", "${A} ${B}")
	writeTemplateFile(t, root, "two.wharf.tmpl", "${C}")

	_, err := renderTemplates(root, nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"3 problem(s)", "${A}", "${B}", "${C}", "one.wharf.tmpl:1", "two.wharf.tmpl:1"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error is missing %q:\n%v", want, err)
		}
	}
}

func TestRenderTemplatesRefusesToOverwriteAFileOfTheRepository(t *testing.T) {
	root := t.TempDir()
	writeTemplateFile(t, root, "app.json.wharf.tmpl", `{"a": "${X}"}`)
	writeTemplateFile(t, root, "app.json", `{"committed": true}`)

	_, err := renderTemplates(root, map[string]string{"X": "1"})
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected an 'already exists' error, got %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(root, "app.json"))
	if string(got) != `{"committed": true}` {
		t.Fatalf("the committed file was overwritten: %s", got)
	}
}

func TestRenderTemplatesIgnoresPlainTmplAndGitDir(t *testing.T) {
	// A plain .tmpl is somebody else's template (Go's, an application's):
	// not ours to render, and never a reason to fail a deploy.
	root := t.TempDir()
	writeTemplateFile(t, root, "page.html.tmpl", "<p>${notAVariable}</p>")
	writeTemplateFile(t, root, "other.tmpl", "${ALSO_NOT}")
	writeTemplateFile(t, root, ".git/hooks/x.wharf.tmpl", "${INSIDE_GIT}")

	rendered, err := renderTemplates(root, nil)
	if err != nil {
		t.Fatalf("unrelated files made the render fail: %v", err)
	}
	if len(rendered) != 0 {
		t.Fatalf("rendered %v", rendered)
	}
	if _, err := os.Stat(filepath.Join(root, "page.html")); !os.IsNotExist(err) {
		t.Fatalf("a plain .tmpl was rendered: %v", err)
	}
}

func TestRenderTemplatesIgnoresABareSuffixName(t *testing.T) {
	root := t.TempDir()
	writeTemplateFile(t, root, ".wharf.tmpl", "${X}")
	rendered, err := renderTemplates(root, nil)
	if err != nil || len(rendered) != 0 {
		t.Fatalf("rendered=%v err=%v", rendered, err)
	}
}

func TestRenderTemplatesNothingToDo(t *testing.T) {
	rendered, err := renderTemplates(t.TempDir(), map[string]string{"A": "b"})
	if err != nil || rendered != nil {
		t.Fatalf("rendered=%v err=%v", rendered, err)
	}
}

func TestRenderTemplatesRefusesASymlinkedTemplate(t *testing.T) {
	// A symlink could point outside the clone, at a file of the agent's own
	// container, and have it rendered into the stack. Refused, by name.
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("host file"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "leak.txt.wharf.tmpl")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}

	_, err := renderTemplates(root, nil)
	if err == nil || !strings.Contains(err.Error(), "leak.txt.wharf.tmpl") {
		t.Fatalf("expected the symlinked template to be refused by name, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "leak.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("the symlink target was rendered into the stack: %v", statErr)
	}
}

func TestRenderTemplatesRefusesAnOversizedTemplate(t *testing.T) {
	root := t.TempDir()
	big := strings.Repeat("x", maxSecretsFile+1)
	writeTemplateFile(t, root, "big.wharf.tmpl", big)

	_, err := renderTemplates(root, nil)
	if err == nil || !strings.Contains(err.Error(), "big.wharf.tmpl") {
		t.Fatalf("expected the oversized template to be refused, got %v", err)
	}
}
