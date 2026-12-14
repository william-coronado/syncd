package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runVerify(t *testing.T, args ...string) (string, error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		verifyLeft, verifyRight, verifyJSON, verifyLimit, verifyStateDirs = "", "", false, 50, nil
		verifyCmd.SilenceUsage = false
	})
	return executeRoot(t, append([]string{"verify"}, args...)...)
}

func verifyTrees(t *testing.T) (string, string) {
	t.Helper()
	left, right := t.TempDir(), t.TempDir()
	for _, root := range []string{left, right} {
		if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return left, right
}

func TestVerifyCmd_IdenticalExitsZero(t *testing.T) {
	left, right := verifyTrees(t)
	out, err := runVerify(t, "--left", left, "--right", right)
	if err != nil || exitCode(err) != 0 {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(out, "result: identical") {
		t.Errorf("output:\n%s", out)
	}
}

func TestVerifyCmd_DifferencesExitFourWithParseableJSON(t *testing.T) {
	left, right := verifyTrees(t)
	// Many unusual names: JSON lists all of them, unlike the capped text.
	names := []string{"tab\tname.txt", "quote\"d.txt", "ünïcödé.txt", "new\nline.txt"}
	for i := 0; i < 30; i++ {
		names = append(names, filepath.Join("many", strings.Repeat("x", i+1)))
	}
	for _, n := range names {
		p := filepath.Join(left, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runVerify(t, "--left", left, "--right", right, "--json")
	if exitCode(err) != exitVerifyDifferences {
		t.Fatalf("exit = %d (err %v)", exitCode(err), err)
	}
	var doc struct {
		Status   string   `json:"status"`
		OnlyLeft []string `json:"only_left"`
		Compared int      `json:"compared"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, out)
	}
	if doc.Status != "different" || len(doc.OnlyLeft) != len(names) || doc.Compared != 1 {
		t.Errorf("doc = %+v", doc)
	}
}

func TestVerifyCmd_TextCapsLongGroups(t *testing.T) {
	left, right := verifyTrees(t)
	for i := 0; i < 5; i++ {
		if err := os.WriteFile(filepath.Join(left, strings.Repeat("y", i+1)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runVerify(t, "--left", left, "--right", right, "--limit", "2")
	if exitCode(err) != exitVerifyDifferences {
		t.Fatalf("exit = %d", exitCode(err))
	}
	if !strings.Contains(out, "ONLY ON LEFT (5)") || !strings.Contains(out, "... and 3 more") {
		t.Errorf("output:\n%s", out)
	}
}

func TestVerifyCmd_UnreadableExitsFive(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads files regardless of permissions")
	}
	left, right := verifyTrees(t)
	p := filepath.Join(right, "a.txt")
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0o644) })
	_, err := runVerify(t, "--left", left, "--right", right)
	if exitCode(err) != exitVerifyUnreadable {
		t.Fatalf("exit = %d (err %v)", exitCode(err), err)
	}
}

func TestVerifyCmd_MissingRootExitsOne(t *testing.T) {
	left, _ := verifyTrees(t)
	_, err := runVerify(t, "--left", left, "--right", filepath.Join(left, "..", "does-not-exist-xyz"))
	if err == nil || exitCode(err) != 1 {
		t.Fatalf("exit = %d (err %v)", exitCode(err), err)
	}
}

func TestDisplayName_EscapesControlCharacters(t *testing.T) {
	for in, want := range map[string]string{
		"plain/ü name.txt":  "plain/ü name.txt",
		"new\nline.txt":     `"new\nline.txt"`,
		"esc\x1b[31mred":    `"esc\x1b[31mred"`,
		"rtl\u202eoverride": `"rtl\u202eoverride"`,
	} {
		if got := displayName(in); got != want {
			t.Errorf("displayName(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestVerifyCmd_TextEscapesNewlineNames(t *testing.T) {
	left, right := verifyTrees(t)
	if err := os.WriteFile(filepath.Join(left, "two\nlines.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, _ := runVerify(t, "--left", left, "--right", right)
	if !strings.Contains(out, `"two\nlines.txt"`) || strings.Contains(out, "two\nlines") {
		t.Errorf("output:\n%s", out)
	}
}
