// editor.go prepares the temp file and command line used to open a modelfile in the user's editor.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"unicode"
)

// maxModelNameInFile caps how much of a model name goes into a temp file name, keeping the full name well under the usual 255 byte limit.
const maxModelNameInFile = 100

// modelfileNameSafe reduces a model name to [A-Za-z0-9._-].
// Model names come from the Ollama server and are untrusted, so nothing else may reach a file name or an editor's argv.
func modelfileNameSafe(modelName string) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			return r
		}
		return '_'
	}, modelName)
	if len(safe) > maxModelNameInFile {
		safe = safe[:maxModelNameInFile]
	}
	return safe
}

// writeTempModelfile writes content to a new temp file named after the model and returns its path.
func writeTempModelfile(modelName, content string) (string, error) {
	f, err := os.CreateTemp("", "gollama_"+modelfileNameSafe(modelName)+"_*.modelfile")
	if err != nil {
		return "", fmt.Errorf("error creating temporary file: %w", err)
	}

	_, err = f.WriteString(content)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", fmt.Errorf("error writing modelfile to temp file: %w", err)
	}
	return f.Name(), nil
}

// splitEditorCommand splits an editor command line into words.
// Single and double quotes group a word; no other shell syntax is recognised.
func splitEditorCommand(command string) ([]string, error) {
	var (
		words  []string
		word   strings.Builder
		quote  rune
		inWord bool
	)
	for _, r := range command {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote = r
			inWord = true
		case unicode.IsSpace(r):
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated %c in editor command %q", quote, command)
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, nil
}

// editorArgv turns the configured editor string into an executable and its arguments.
// The result is executed directly, never through a shell, so nothing appended to it is expanded or evaluated.
func editorArgv(editor string) ([]string, error) {
	// A value that names an executable as written is used verbatim, so quote characters in a literal path are not read as quoting.
	if literal := strings.TrimSpace(editor); literal != "" {
		if _, err := exec.LookPath(literal); err == nil {
			return []string{literal}, nil
		}
	}

	words, err := splitEditorCommand(editor)
	if err != nil {
		return nil, err
	}
	if len(words) == 0 {
		return nil, errors.New("no editor configured")
	}

	// An unquoted executable path can itself contain spaces ("/Applications/Visual Studio Code.app/.../code"), so prefer the longest leading run of words that names an executable.
	for n := len(words); n > 1; n-- {
		candidate := strings.Join(words[:n], " ")
		if _, err := exec.LookPath(candidate); err == nil {
			return append([]string{candidate}, words[n:]...), nil
		}
	}
	return words, nil
}
