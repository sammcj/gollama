package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ollama/ollama/api"
)

// hostileModelName is the payload from GHSA-m9f6-hvc8-94cw: if the temp file path ever reaches a shell it creates ./PWN.
const hostileModelName = "x$(touch${IFS}PWN)"

// newFakeOllama serves just enough of the Ollama API for the edit flow.
func newFakeOllama(t *testing.T) *api.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/show" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"modelfile":"FROM scratch\n"}`))
	}))
	t.Cleanup(srv.Close)

	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parsing test server URL: %v", err)
	}
	return api.NewClient(base, srv.Client())
}

// installFakeEditor puts an editor on PATH that records its arguments, one per line, and returns the path of that record.
func installFakeEditor(t *testing.T, name string) string {
	t.Helper()
	binDir := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args")
	// Write then rename so a waiting test never reads a partially written record.
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + ".tmp' && mv '" + argsFile + ".tmp' '" + argsFile + "'\n"
	if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
		t.Fatalf("writing fake editor: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argsFile
}

// isolateEditorEnv keeps the test away from the developer's real config, temp dir and working directory.
func isolateEditorEnv(t *testing.T, editor string) (workDir string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("EDITOR", editor)
	workDir = t.TempDir()
	t.Chdir(workDir)
	return workDir
}

func waitForFile(t *testing.T, paths ...string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, p := range paths {
			if _, err := os.Stat(p); err == nil {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("none of %v appeared", paths)
}

func TestStartExternalEditorDoesNotEvaluateModelName(t *testing.T) {
	workDir := isolateEditorEnv(t, "fake-editor --flag")
	argsFile := installFakeEditor(t, "fake-editor")
	marker := filepath.Join(workDir, "PWN")

	tempPath, err := startExternalEditor(newFakeOllama(t), hostileModelName)
	if err != nil {
		t.Fatalf("startExternalEditor: %v", err)
	}

	waitForFile(t, argsFile, marker)

	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("model name was evaluated by a shell: %s exists", marker)
	}

	if name := filepath.Base(tempPath); !regexp.MustCompile(`^gollama_[A-Za-z0-9._-]+\.modelfile$`).MatchString(name) {
		t.Errorf("temp file name %q carries unsanitised model name characters", name)
	}

	got, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("reading editor args: %v", err)
	}
	if want := "--flag\n" + tempPath + "\n"; string(got) != want {
		t.Errorf("editor argv = %q, want %q", strings.Split(string(got), "\n"), strings.Split(want, "\n"))
	}
}

func TestModelfileNameSafe(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "llama3.2", "llama3.2"},
		{"tag and namespace", "hf.co/user/Some-Model_GGUF:Q4_K_M", "hf.co_user_Some-Model_GGUF_Q4_K_M"},
		{"command substitution", hostileModelName, "x__touch__IFS_PWN_"},
		{"backticks and quote breakout", "a`id`\";id;\"", "a_id___id__"},
		{"whitespace and glob", "a b\t*\n", "a_b___"},
		{"non-ASCII", "modèle", "mod_le"},
		{"truncated", strings.Repeat("a", 300), strings.Repeat("a", maxModelNameInFile)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := modelfileNameSafe(tt.in); got != tt.want {
				t.Errorf("modelfileNameSafe(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestSplitEditorCommand(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    []string
		wantErr bool
	}{
		{"single word", "vim", []string{"vim"}, false},
		{"flags", "subl  -w", []string{"subl", "-w"}, false},
		{"double quoted path", `"/opt/My Editor/bin/edit" --wait`, []string{"/opt/My Editor/bin/edit", "--wait"}, false},
		{"single quoted argument", `emacsclient -a '' -c`, []string{"emacsclient", "-a", "", "-c"}, false},
		{"shell syntax stays literal", "ed $(id) ; `id`", []string{"ed", "$(id)", ";", "`id`"}, false},
		{"empty", "  ", nil, false},
		{"unterminated quote", `"code --wait`, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := splitEditorCommand(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("splitEditorCommand(%q) error = %v, wantErr %v", tt.in, err, tt.wantErr)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("splitEditorCommand(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestEditorArgv(t *testing.T) {
	// Mirrors the README's VS Code example: an unquoted executable path containing spaces.
	spacedDir := filepath.Join(t.TempDir(), "Visual Studio Code.app", "bin")
	if err := os.MkdirAll(spacedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	spacedCode := filepath.Join(spacedDir, "code")
	if err := os.WriteFile(spacedCode, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// A literal path may contain quote characters, which must not be read as quoting.
	quoteDir := filepath.Join(t.TempDir(), "O'Neil", "bin")
	if err := os.MkdirAll(quoteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	quoteEditor := filepath.Join(quoteDir, "editor")
	if err := os.WriteFile(quoteEditor, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		editor  string
		want    []string
		wantErr bool
	}{
		{"bare command", "code", []string{"code"}, false},
		{"literal path containing a quote", quoteEditor, []string{quoteEditor}, false},
		{"double quoted path containing a quote, with flag", `"` + quoteEditor + `" -w`, []string{quoteEditor, "-w"}, false},
		{"command with flag", "subl -w", []string{"subl", "-w"}, false},
		{"unquoted path with spaces", spacedCode, []string{spacedCode}, false},
		{"unquoted path with spaces and flag", spacedCode + " --wait", []string{spacedCode, "--wait"}, false},
		{"quoted path with spaces and flag", `"` + spacedCode + `" --wait`, []string{spacedCode, "--wait"}, false},
		{"empty", "", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := editorArgv(tt.editor)
			if (err != nil) != tt.wantErr {
				t.Fatalf("editorArgv(%q) error = %v, wantErr %v", tt.editor, err, tt.wantErr)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("editorArgv(%q) = %q, want %q", tt.editor, got, tt.want)
			}
		})
	}
}

func TestEditModelfileDoesNotEvaluateModelName(t *testing.T) {
	workDir := isolateEditorEnv(t, "fake-editor --flag")
	argsFile := installFakeEditor(t, "fake-editor")

	msg, err := editModelfile(newFakeOllama(t), hostileModelName)
	if err != nil {
		t.Fatalf("editModelfile: %v", err)
	}
	if !strings.Contains(msg, "No changes made") {
		t.Errorf("editModelfile message = %q, want a no-change message", msg)
	}

	if _, err := os.Stat(filepath.Join(workDir, "PWN")); err == nil {
		t.Fatal("model name was evaluated by a shell")
	}

	got, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("reading editor args: %v", err)
	}
	args := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	if len(args) != 2 || args[0] != "--flag" || !regexp.MustCompile(`^gollama_[A-Za-z0-9._-]+\.modelfile$`).MatchString(filepath.Base(args[1])) {
		t.Errorf("editor argv = %q, want [--flag <sanitised temp path>]", args)
	}
}
