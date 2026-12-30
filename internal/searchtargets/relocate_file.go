package searchtargets

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/lgldsilva/semidx/internal/chunker"
	"github.com/lgldsilva/semidx/internal/privacy"
)

// Allow for growth since indexing (default limit 1 MiB). A truncated
// prefix cannot establish uniqueness, so reject the entire file on overflow.
const maxRelocateFileBytes = 4 << 20

func readLocalFile(root, path string) (string, string) {
	local := filepath.FromSlash(path)
	switch {
	case !fs.ValidPath(path) || !filepath.IsLocal(local) || strings.ContainsAny(path, ":\\\r\n"):
		return "", "path is outside the checkout"
	case privacy.IsSensitive(local):
		return "", "sensitive path is not read"
	case !chunker.ShouldIndex(local) || !chunker.IsCodeFile(local):
		return "", "not a source file"
	}
	info, err := checkLocalPath(root, local)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", "file not found in the current checkout"
		}
		return "", "path is not a regular file inside the checkout"
	}
	if info.Size() > maxRelocateFileBytes {
		return "", "file is larger than 4 MiB"
	}
	f, err := os.OpenInRoot(root, local)
	if err != nil {
		return "", "file could not be read"
	}
	defer func() { _ = f.Close() }()
	return readSource(f, info)
}

// OpenInRoot confines symlinks to the root but would allow an alias for a
// sensitive file inside it. Refuse links in every component before opening.
func checkLocalPath(root, local string) (fs.FileInfo, error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	var info fs.FileInfo
	var prefix string
	for part := range strings.SplitSeq(local, string(filepath.Separator)) {
		prefix = filepath.Join(prefix, part)
		info, err = dir.Lstat(prefix)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fs.ErrInvalid
		}
	}
	if !info.Mode().IsRegular() {
		return nil, fs.ErrInvalid
	}
	return info, nil
}

func readSource(f *os.File, expected fs.FileInfo) (string, string) {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(expected, info) {
		return "", "file changed while opening"
	}
	data, err := io.ReadAll(io.LimitReader(f, maxRelocateFileBytes+1))
	if err != nil {
		return "", "file could not be read"
	}
	if len(data) > maxRelocateFileBytes {
		return "", "file is larger than 4 MiB"
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return "", "binary file"
	}
	return boundedLines(string(data)), ""
}

// Give the first and last line the same boundaries as interior lines.
func boundedLines(s string) string {
	return "\n" + strings.TrimSuffix(strings.ReplaceAll(s, "\r\n", "\n"), "\n") + "\n"
}
