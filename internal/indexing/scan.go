package indexing

import (
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lgldsilva/semidx/internal/chunker"
)

// ScanResult is what a walk of a project tree found and what it could not see.
type ScanResult struct {
	Files      []string // eligible files, capped at maxFiles
	Total      int      // eligible files before the cap
	Unreadable []string // project-relative slash paths ("." = the root) the walk could not list

	// GitIgnored holds the slash paths this scan dropped because git ignores
	// them. When IgnoreErr is set git did not apply every rule, so they are not
	// proven ignored.
	GitIgnored map[string]bool
	IgnoreErr  error
}

// Partial reports whether the scan may have missed files.
func (r ScanResult) Partial() bool { return len(r.Unreadable) > 0 || r.IgnoreErr != nil }

// Missed reports whether the slash path rel may be absent from Files because of
// a failure: it lies under an entry the walk could not list, or was dropped by
// ignore rules git could not fully apply.
func (r ScanResult) Missed(rel string) bool {
	return underAny(r.Unreadable, rel) || (r.IgnoreErr != nil && r.GitIgnored[rel])
}

// Excludes reports whether an exclusion rule, and not a failure or the file cap,
// kept the slash path rel out of the scan: an ignored directory name, a file
// type that is not indexed, or a git ignore rule.
func (r ScanResult) Excludes(rel string) bool {
	if r.IgnoreErr == nil && r.GitIgnored[rel] {
		return true
	}
	parts := strings.Split(rel, "/")
	return slices.ContainsFunc(parts[:len(parts)-1], chunker.IsIgnoredDir) ||
		!Eligible(filepath.FromSlash(rel))
}

// ScanFiles returns the files of ScanProject, for callers that do not need to
// know whether the scan was partial.
func ScanFiles(projectPath string, maxFiles int) ([]string, error) {
	res, err := ScanProject(projectPath, maxFiles)
	return res.Files, err
}

// ScanProject walks projectPath, skipping ignored dirs and non-indexable files,
// and caps the result at maxFiles (0 = unlimited). In git repositories the
// walk additionally drops paths git ignores, so local tooling trees (build
// output, vendored/cloned dependencies) never reach the index. Entries the walk
// cannot list are reported in Unreadable: a file missing from Files is only
// known to be absent when no unreadable entry covers it.
func ScanProject(projectPath string, maxFiles int) (ScanResult, error) {
	var files, rels, unreadable []string
	err := filepath.WalkDir(projectPath, func(path string, d fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(projectPath, path)
		if err != nil {
			// A directory removed during the walk is gone, not unreadable; a
			// missing root proves nothing about its files.
			if rel == "." || !errors.Is(err, fs.ErrNotExist) {
				unreadable = append(unreadable, filepath.ToSlash(rel))
			}
			return nil // skip unreadable entries
		}
		if d.IsDir() {
			if chunker.IsIgnoredDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if Eligible(rel) {
			files = append(files, path)
			rels = append(rels, rel)
		}
		return nil
	})
	if err != nil {
		return ScanResult{}, err
	}
	ignored, ignoreErr := gitIgnoredPaths(projectPath, rels)
	ignoredDirs, dirsErr := gitIgnoredPaths(projectPath, unreadable)
	if dirsErr != nil {
		ignoredDirs = nil // not proven ignored: keep reporting them
	}
	files = dropIgnored(files, ignored, rels)
	res := ScanResult{
		Files:      files,
		Total:      len(files),
		Unreadable: dropIgnored(unreadable, ignoredDirs, unreadable),
		GitIgnored: ignored,
		IgnoreErr:  errors.Join(ignoreErr, dirsErr),
	}
	if maxFiles > 0 && len(files) > maxFiles {
		res.Files = files[:maxFiles]
	}
	return res, nil
}

// dropIgnored returns the items whose relative path (same index) is not ignored.
func dropIgnored(items []string, ignored map[string]bool, rels []string) []string {
	if len(ignored) == 0 {
		return items
	}
	kept := make([]string, 0, len(items))
	for i, item := range items {
		if !ignored[filepath.ToSlash(rels[i])] {
			kept = append(kept, item)
		}
	}
	return kept
}

// underAny reports whether the slash path rel is one of dirs or inside one.
func underAny(dirs []string, rel string) bool {
	for _, dir := range dirs {
		if dir == "." || rel == dir || strings.HasPrefix(rel, dir+"/") {
			return true
		}
	}
	return false
}

// projectInventory returns every eligible project-relative path, independent
// of the incremental file set or --max-files limit used for this run, plus the
// scan it comes from. The inventory lets language analyzers resolve source-root
// imports to their real on-disk directories even when the current run only
// visits changed files.
func projectInventory(projectPath string) (inventory []string, scan ScanResult, ok bool) {
	scan, err := ScanProject(projectPath, 0)
	if err != nil {
		return nil, scan, false
	}
	inventory = make([]string, 0, len(scan.Files))
	for _, path := range scan.Files {
		rel, err := filepath.Rel(projectPath, path)
		if err != nil || rel == "." || !filepath.IsLocal(rel) {
			continue
		}
		inventory = append(inventory, filepath.ToSlash(rel))
	}
	return inventory, scan, true
}
