package scan

import (
	"os"
	"path/filepath"
	"strings"
)

type Entry struct {
	PathRel string
	Size    int64
	Mtime   int64
	IsDir   bool
}

func ScanDir(root string) ([]Entry, error) {
	var out []Entry
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsPermission(err) {
				// Only return SkipDir if it is actually a directory.
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil // Skip this file, continue walking
			}
			// Robustness: If file vanished during scan (race condition), skip it instead of aborting sync.
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}

		// SAFETY: Always ignore internal trash directory to prevent "Trash Loop"
		// (uploading deleted files back to cloud).
		if d.IsDir() && d.Name() == ".driftsync_trash" {
			return filepath.SkipDir
		}
		if strings.HasPrefix(d.Name(), ".driftsync-tmp-") {
			return nil
		}

		// SAFETY: Ignore common system garbage files
		if !d.IsDir() && (d.Name() == ".DS_Store" || d.Name() == "Thumbs.db" || d.Name() == "desktop.ini") {
			return nil
		}

		// Robustness & Safety: Skip symlinks, Windows NTFS junctions (ModeIrregular),
		// sockets, pipes, and devices to avoid escaping the sync root or sync loops.
		if d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() && !d.Type().IsRegular() {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			// Robustness: On Windows/macOS, some system files or cloud placeholders
			// might be unreadable. Skip them instead of aborting the whole sync.
			return nil
		}
		out = append(out, Entry{
			PathRel: filepath.ToSlash(rel),
			Size:    info.Size(),
			Mtime:   info.ModTime().Unix(),
			IsDir:   d.IsDir(),
		})
		return nil
	})
	return out, err
}
