package syncer

import (
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xiaochun-z/driftsync/internal/graph"
)

// --- Path helpers ---

// itemPathRel converts a DriveItem's ParentReference + Name into a relative path
// suitable for use as a local filesystem path and DB key.
func (s *Syncer) itemPathRel(it graph.DriveItem) string {
	pp := ""
	if it.ParentReference != nil {
		pp = it.ParentReference.Path
	}
	if pp == "" && it.Name == "root" {
		// Drive root folder itself has no parent path
		return ""
	}
	pp = strings.TrimPrefix(pp, "/drive/root:")
	return strings.TrimPrefix(filepath.ToSlash(filepath.Join(pp, it.Name)), "/")
}

var internalConflictFileRe = regexp.MustCompile(`(?:\.(?:cloud|local))?-conflict-\d{8}(?:-\d{6})?(?:-[A-Za-z0-9]+)?(?:\.[^./]+)?$`)

// isInternalConflictFile reports whether path is a conflict copy created by driftsync.
// Conflict copies are never re-uploaded.
func isInternalConflictFile(pathRel string) bool {
	base := path.Base(filepath.ToSlash(pathRel))
	return internalConflictFileRe.MatchString(base)
}

// makeConflictPath returns a conflict-copy path in the same directory as localPath.
func makeConflictPath(localPath, tag string) string {
	ext := filepath.Ext(localPath)
	base := strings.TrimSuffix(filepath.Base(localPath), ext)
	name := fmt.Sprintf("%s.%s-conflict-%s-%s%s", base, tag, time.Now().Format("20060102-150405"), rand.Text(), ext)
	return filepath.Join(filepath.Dir(localPath), name)
}

// makeConflictName returns a conflict-copy relative path for a given pathRel.
func makeConflictName(pathRel, tag string) string {
	ext := filepath.Ext(pathRel)
	base := strings.TrimSuffix(filepath.Base(pathRel), ext)
	name := fmt.Sprintf("%s.%s-conflict-%s-%s%s", base, tag, time.Now().Format("20060102-150405"), rand.Text(), ext)
	return filepath.ToSlash(filepath.Join(filepath.Dir(pathRel), name))
}

// pathKey normalizes a relative path for set lookups on case-insensitive
// filesystems (Windows and macOS).
func pathKey(rel string) string {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(rel)
	}
	return rel
}

// isSameLocalFile reports whether two local paths refer to the same existing
// filesystem entry (e.g. a case-only rename on Windows/macOS).
func isSameLocalFile(a, b string) bool {
	ia, errA := os.Lstat(a)
	if errA != nil {
		return false
	}
	ib, errB := os.Lstat(b)
	if errB != nil {
		return false
	}
	return os.SameFile(ia, ib)
}

// renameCaseOnly updates the on-disk casing of an entry on case-insensitive
// filesystems via a two-step rename through a sibling temporary name.
func renameCaseOnly(oldPath, newPath string) error {
	if oldPath == newPath {
		return nil
	}
	tmpPath := filepath.Join(filepath.Dir(oldPath), ".driftsync-tmp-case-"+rand.Text())
	if err := os.Rename(oldPath, tmpPath); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, newPath); err != nil {
		_ = os.Rename(tmpPath, oldPath)
		return err
	}
	return nil
}

// --- Trash & Path Safety ---

// ensureWithinRootNoSymlink verifies target stays inside root and that no
// existing path component strictly under root is a symbolic link or Windows
// directory junction / reparse point.
func ensureWithinRootNoSymlink(root, target string) error {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return fmt.Errorf("invalid sync path %q: %w", target, err)
	}
	if rel == "." {
		return nil
	}
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("path escapes sync root: %q", target)
	}
	cur := root
	lastExisting := root
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return err
		}
		if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("refusing to traverse symlink or junction inside sync root: %s", cur)
		}
		lastExisting = cur
	}
	if lastExisting != root {
		if rootReal, err := filepath.EvalSymlinks(root); err == nil {
			if curReal, err := filepath.EvalSymlinks(lastExisting); err == nil {
				relReal, err := filepath.Rel(rootReal, curReal)
				if err != nil || (relReal != "." && !filepath.IsLocal(relReal)) {
					return fmt.Errorf("resolved path escapes sync root: %s", lastExisting)
				}
			}
		}
	}
	return nil
}

func trimUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	out := s[:maxBytes]
	for len(out) > 0 && !utf8.ValidString(out) {
		out = out[:len(out)-1]
	}
	return out
}

// moveToTrash moves path into .driftsync_trash/ with a timestamped name that
// encodes the original relative path, preventing collisions and aiding recovery.
func (s *Syncer) moveToTrash(p string) error {
	if err := ensureWithinRootNoSymlink(s.cfg.LocalPath, p); err != nil {
		return err
	}
	if _, err := os.Lstat(p); os.IsNotExist(err) {
		return nil
	}

	trashDir := filepath.Join(s.cfg.LocalPath, ".driftsync_trash")
	// Never operate inside the trash folder itself.
	if relTrash, err := filepath.Rel(trashDir, p); err == nil && (relTrash == "." || filepath.IsLocal(relTrash)) {
		return nil
	}

	if err := os.MkdirAll(trashDir, 0o755); err != nil {
		return err
	}

	rel, err := filepath.Rel(s.cfg.LocalPath, p)
	if err != nil {
		rel = filepath.Base(p)
	}
	slashRel := filepath.ToSlash(rel)
	safeName := strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(slashRel)
	ts := time.Now().Format("20060102-150405.000") // millisecond precision avoids collisions
	suffix := fmt.Sprintf(".%s.deleted", ts)

	// Guard against ENAMETOOLONG (255-byte filename limit on most filesystems).
	const maxTrashNameBytes = 200
	if len(safeName)+len(suffix) > maxTrashNameBytes {
		sum := sha256.Sum256([]byte(slashRel))
		hashTag := fmt.Sprintf("_%x", sum[:6])
		base := strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(filepath.Base(p))
		budget := maxTrashNameBytes - len(suffix) - len(hashTag)
		if budget < 16 {
			budget = 16
		}
		safeName = trimUTF8Bytes(base, budget) + hashTag
	}

	dest := filepath.Join(trashDir, safeName+suffix)
	return os.Rename(p, dest)
}

// --- Change tracking and summary ---

func (s *Syncer) trackChange(action, rel string, size int64) {
	s.mu.Lock()
	switch {
	case strings.Contains(action, "upload"):
		s.uploaded = append(s.uploaded, rel)
	case strings.Contains(action, "download"):
		s.downloaded = append(s.downloaded, rel)
	default:
		s.deleted = append(s.deleted, rel)
	}
	s.mu.Unlock()

	if s.cfg.Log != nil && s.cfg.Log.Verbose {
		log.Printf("[%s] %s (%d bytes)", strings.ToUpper(action), rel, size)
	}

	if s.OnSyncEvent != nil {
		s.OnSyncEvent(action, rel)
	}
}

func (s *Syncer) trackChecked(rel string) {
	if s.cfg.Log != nil && s.cfg.Log.ListChecked {
		log.Printf("[check] %s", rel)
	}
}

func (s *Syncer) printSummary() {
	s.mu.Lock()
	ups, dls, dels := s.uploaded, s.downloaded, s.deleted
	s.uploaded, s.downloaded, s.deleted = nil, nil, nil
	s.mu.Unlock()

	if len(ups) > 0 {
		log.Println("☁️  Uploaded:")
		for _, f := range ups {
			log.Printf("   ↑ %s", f)
		}
	}
	if len(dls) > 0 {
		log.Println("⬇️  Downloaded:")
		for _, f := range dls {
			log.Printf("   ↓ %s", f)
		}
	}
	if len(dels) > 0 {
		log.Println("🗑️  Deleted:")
		for _, f := range dels {
			log.Printf("   × %s", f)
		}
	}
	log.Printf("==== SUMMARY: Up %d, Down %d, Del %d ====", len(ups), len(dls), len(dels))
}
