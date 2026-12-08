package store

import (
	"crypto/sha256"
	"database/sql/driver"
	"encoding/hex"
	"fmt"
	"strings"

	"modernc.org/sqlite"
)

// SQL functions the SQLite erasure triggers need, registered for every
// connection of this driver (a database opened by another program without
// them refuses those deletes):
//   - speechkit_subject_ref(account) is SubjectReference (sqlite:037);
//   - speechkit_file_handle(path) is FileHandle (sqlite:038).
func init() {
	sqlite.MustRegisterDeterministicScalarFunction("speechkit_file_handle", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		switch v := args[0].(type) {
		case string:
			return FileHandle(v), nil
		case []byte:
			return FileHandle(string(v)), nil
		default:
			return nil, fmt.Errorf("speechkit_file_handle: path must be text")
		}
	})
	sqlite.MustRegisterDeterministicScalarFunction("speechkit_subject_ref", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		switch v := args[0].(type) {
		case string:
			return SubjectReference(v), nil
		case []byte:
			return SubjectReference(string(v)), nil
		default:
			return nil, fmt.Errorf("speechkit_subject_ref: account must be text")
		}
	})
}

// UncleanHandlePrefix marks the handle of a recorded path that cannot be
// cleaned (a ".." segment, or no file name): the remover refuses it, so the
// erasure stays blocked instead of guessing.
const UncleanHandlePrefix = "unclean:"

// FileHandle is how a deletion records a wake-word clip without the ids its
// path holds. A clip lives at <org>/<user>/<id>.wav (relative to the wake-word
// directory); its handle is hex(sha256("<org>/<user>")) + "/" + "<id>.wav":
// the cleaned directory's hash, never its names, plus the exact file name.
// Cleaning: separators are "/" or "\", empty and "." segments are dropped (so
// "./org/alice" and "org/alice" agree); a ".." segment or a missing, "." or
// ".." name gives UncleanHandlePrefix + the hash of the whole path. The
// remover finds the one directory whose relative path has that hash, so a clip
// of the same name in another account's directory is never touched. A path
// without a directory is its own handle. Postgres computes the same in SQL
// (speechkit_file_handle, postgres:040).
func FileHandle(path string) string {
	norm := strings.ReplaceAll(path, `\`, "/")
	unclean := func() string {
		sum := sha256.Sum256([]byte(norm))
		return UncleanHandlePrefix + hex.EncodeToString(sum[:])
	}
	i := strings.LastIndex(norm, "/")
	if i < 0 {
		if norm == "." || norm == ".." {
			return unclean()
		}
		return norm
	}
	name := norm[i+1:]
	var segments []string
	for _, seg := range strings.Split(norm[:i], "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			return unclean()
		}
		segments = append(segments, seg)
	}
	if name == "" || name == "." || name == ".." {
		return unclean()
	}
	if len(segments) == 0 {
		return name
	}
	return DirectoryHash(strings.Join(segments, "/")) + "/" + name
}

// DirectoryHash is the hash FileHandle uses for a cleaned relative directory.
func DirectoryHash(relDir string) string {
	sum := sha256.Sum256([]byte(relDir))
	return hex.EncodeToString(sum[:])
}
