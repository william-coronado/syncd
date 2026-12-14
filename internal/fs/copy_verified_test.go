package fs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCopyVerified(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "doc"), []byte("AAAA"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "doc"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	want, err := FileBLAKE3(filepath.Join(src, "doc"))
	if err != nil {
		t.Fatal(err)
	}
	source, err := OpenTree(src)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	dest, err := OpenTree(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer dest.Close()

	requireUntouched := func(t *testing.T) {
		t.Helper()
		if b, _ := os.ReadFile(filepath.Join(dst, "doc")); string(b) != "old" {
			t.Fatalf("destination changed to %q", b)
		}
		entries, _ := os.ReadDir(dst)
		if len(entries) != 1 {
			t.Fatalf("staged copy left behind: %v", entries)
		}
	}

	t.Run("same-size edit is refused", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(src, "doc"), []byte("BBBB"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := CopyVerified(source, "doc", dest, "doc", true, nil, nil, Expected{Size: 4, Hash: want})
		if !errors.Is(err, ErrSourceChanged) {
			t.Fatalf("err = %v, want ErrSourceChanged", err)
		}
		requireUntouched(t)
	})

	t.Run("size change is refused", func(t *testing.T) {
		err := CopyVerified(source, "doc", dest, "doc", true, nil, nil, Expected{Size: 5, Hash: want})
		if !errors.Is(err, ErrSourceChanged) {
			t.Fatalf("err = %v, want ErrSourceChanged", err)
		}
		requireUntouched(t)
	})

	t.Run("scanned content is published", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(src, "doc"), []byte("AAAA"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := CopyVerified(source, "doc", dest, "doc", true, nil, nil, Expected{Size: 4, Hash: want}); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(filepath.Join(dst, "doc")); string(b) != "AAAA" {
			t.Fatalf("destination = %q, want AAAA", b)
		}
	})
}
