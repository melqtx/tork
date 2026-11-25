package filemove

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func init() { SetSkipOSTrashForTests(true) }

func TestMoveToTrashPlatformHandlesCollisions(t *testing.T) {
	root := t.TempDir()
	trashDir := filepath.Join(root, "trash")
	src1 := filepath.Join(root, "movie.mkv")
	src2 := filepath.Join(root, "sub", "movie.mkv")
	if err := os.MkdirAll(filepath.Dir(src2), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src1, []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src2, []byte("second"), 0o644); err != nil {
		t.Fatal(err)
	}

	trashed, err := moveToTrashPlatform(src1, trashDir)
	if err != nil || !trashed {
		t.Fatalf("first trash: trashed=%v err=%v", trashed, err)
	}
	if _, err := os.Stat(src1); !os.IsNotExist(err) {
		t.Fatalf("src1 should be gone, stat err=%v", err)
	}

	trashed, err = moveToTrashPlatform(src2, trashDir)
	if err != nil || !trashed {
		t.Fatalf("second trash: trashed=%v err=%v", trashed, err)
	}
	if _, err := os.Stat(src2); !os.IsNotExist(err) {
		t.Fatalf("src2 should be gone, stat err=%v", err)
	}

	filesDir := trashDir
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		filesDir = filepath.Join(trashDir, "files")
	}
	got1, err := os.ReadFile(filepath.Join(filesDir, "movie.mkv"))
	if err != nil || string(got1) != "first" {
		t.Fatalf("trashed file 1 = %q, err=%v", string(got1), err)
	}
	got2, err := os.ReadFile(filepath.Join(filesDir, "movie-2.mkv"))
	if err != nil || string(got2) != "second" {
		t.Fatalf("trashed file 2 = %q, err=%v", string(got2), err)
	}
}
