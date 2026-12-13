package main

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// zipDirectory zips root into out. If withCores is false, the cores/ subtree
// is skipped (settings and other card data only).
func zipDirectory(root, out string, withCores bool) error {
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	w := zip.NewWriter(f)

	root = filepath.Clean(root)
	walkErr := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if !withCores && (rel == "cores" || strings.HasPrefix(rel, "cores/")) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if info.IsDir() {
			return nil // zip.Writer creates implicit dir entries via file paths
		}
		hdr := &zip.FileHeader{Name: rel, Method: zip.Deflate}
		hdr.SetMode(info.Mode())
		dst, err := w.CreateHeader(hdr)
		if err != nil {
			return err
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		// Close immediately: deferring inside the walk callback would hold
		// one FD per backed-up file until the whole walk finishes.
		_, err = io.Copy(dst, src)
		closeErr := src.Close()
		if err != nil {
			return err
		}
		return closeErr
	})
	// Close in order: writer finalizes the central directory, then the file.
	// Any error here means the zip on disk is truncated/corrupt — report it
	// instead of claiming success.
	if walkErr != nil {
		w.Close()
		f.Close()
		os.Remove(out)
		return walkErr
	}
	if err := w.Close(); err != nil {
		f.Close()
		os.Remove(out)
		return fmt.Errorf("finalize zip: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(out)
		return fmt.Errorf("write zip: %w", err)
	}
	return nil
}
