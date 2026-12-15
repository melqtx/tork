package filemove

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRenameNeverReplacesDestination(t *testing.T) {
	root := t.TempDir()
	old, next := filepath.Join(root, "old"), filepath.Join(root, "next")
	for path, data := range map[string]string{old: "source", next: "destination"} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Rename(old, next); err == nil {
		t.Fatal("overwrote an existing destination")
	}
	for path, want := range map[string]string{old: "source", next: "destination"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("collision changed %s: %v", path, err)
		}
	}
	if err := os.Remove(next); err != nil {
		t.Fatal(err)
	}
	if err := Rename(old, next); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("successful move left the source behind")
	}
}

func TestRenameNeverReplacesDirectory(t *testing.T) {
	root := t.TempDir()
	old, next := filepath.Join(root, "old"), filepath.Join(root, "next")
	for _, path := range []string{old, next} {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := Rename(old, next); err == nil {
		t.Fatal("replaced an existing directory")
	}
}

func TestMoveCrossDeviceRegularFileAndDir(t *testing.T) {
	root := t.TempDir()
	srcFile := filepath.Join(root, "src.bin")
	dstFile := filepath.Join(root, "dst.bin")
	if err := os.WriteFile(srcFile, []byte("cross-device payload"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := moveCrossDevice(srcFile, dstFile); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(srcFile); !os.IsNotExist(err) {
		t.Fatal("source file still exists after cross-device move")
	}
	got, err := os.ReadFile(dstFile)
	if err != nil || string(got) != "cross-device payload" {
		t.Fatalf("dstFile = %q, %v", got, err)
	}
	// Never overwrite an existing destination.
	srcFile2 := filepath.Join(root, "src2.bin")
	if err := os.WriteFile(srcFile2, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := moveCrossDevice(srcFile2, dstFile); err == nil {
		t.Fatal("moveCrossDevice overwrote existing file")
	}

	// Directory tree move.
	srcDir := filepath.Join(root, "srcdir")
	dstDir := filepath.Join(root, "dstdir")
	if err := os.MkdirAll(filepath.Join(srcDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "sub", "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := moveCrossDevice(srcDir, dstDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(srcDir); !os.IsNotExist(err) {
		t.Fatal("source dir still exists after cross-device move")
	}
	if got, err := os.ReadFile(filepath.Join(dstDir, "sub", "a.txt")); err != nil || string(got) != "hello" {
		t.Fatalf("moved dir file = %q, %v", got, err)
	}

	// Symlink rejection.
	target := filepath.Join(root, "target.txt")
	if err := os.WriteFile(target, []byte("t"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := moveCrossDevice(link, filepath.Join(root, "out.txt")); err == nil {
		t.Fatal("moveCrossDevice accepted a symlink")
	}
}
