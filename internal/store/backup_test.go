package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBackup_KeepsOneRestorableFile(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateProductionEnv("0eu", nil); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(t.TempDir(), "backups") // does not exist yet
	path, err := st.Backup(dir)
	if err != nil {
		t.Fatalf("first backup: %v", err)
	}
	if path != filepath.Join(dir, BackupFileName) {
		t.Fatalf("unexpected backup path %q", path)
	}

	// A second backup (with newer data) replaces the first: still one file.
	if err := st.CreateProductionEnv("0xx", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Backup(dir); err != nil {
		t.Fatalf("second backup: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != BackupFileName {
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected exactly one backup file, got %v", names)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup must be owner-only (0600), got %v", fi.Mode().Perm())
	}

	// The backup is a complete, openable database with the latest data.
	restored, err := Open(path)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer restored.Close()
	for _, name := range []string{"0eu", "0xx"} {
		if e, err := restored.GetEnvironment(name); err != nil || e == nil {
			t.Fatalf("backup missing env %q: %v", name, err)
		}
	}
}

func TestBackup_LeftoverTempFileDoesNotBlock(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	dir := t.TempDir()
	// Simulate a previous run that crashed mid-backup.
	if err := os.WriteFile(filepath.Join(dir, BackupFileName+".tmp"), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Backup(dir); err != nil {
		t.Fatalf("backup with leftover temp file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, BackupFileName+".tmp")); !os.IsNotExist(err) {
		t.Fatal("temp file should not remain after a successful backup")
	}
}

func TestBackup_EmptyDirIsError(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Backup(""); err == nil {
		t.Fatal("expected error for empty backup dir")
	}
}
