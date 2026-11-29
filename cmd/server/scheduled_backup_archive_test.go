package main

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteBackupArchiveProducesReadableTarGzip(t *testing.T) {
	root := t.TempDir()
	dumpPath := filepath.Join(root, "database.dump")
	if err := os.WriteFile(dumpPath, []byte("database-fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(filepath.Join(dataDir, "uploads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "uploads", "logo.txt"), []byte("logo-fixture"), 0o600); err != nil {
		t.Fatal(err)
	}

	archivePath := filepath.Join(root, "backup.tar.gz")
	if err := writeBackupArchive(archivePath, dumpPath, dataDir); err != nil {
		t.Fatalf("write backup archive: %v", err)
	}

	file, err := os.Open(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatalf("open gzip archive: %v", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	entries := map[string]string{}
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read tar entry: %v", err)
		}
		content, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read %s: %v", header.Name, err)
		}
		entries[header.Name] = string(content)
	}
	if entries["database.dump"] != "database-fixture" {
		t.Fatalf("database dump entry = %q", entries["database.dump"])
	}
	if entries["data/uploads/logo.txt"] != "logo-fixture" {
		t.Fatalf("upload entry = %q", entries["data/uploads/logo.txt"])
	}
}
